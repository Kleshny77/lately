#!/usr/bin/env python3
"""Run an isolated Lately API with synthetic meal history."""

from datetime import date, timedelta
from http.client import HTTPConnection, HTTPException
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import signal
import subprocess
import sys
import tempfile
from time import monotonic, sleep
from types import SimpleNamespace
from urllib.parse import urlencode


ROOT = Path(__file__).resolve().parents[1]
LOCAL_HOST = "127.0.0.1"
POSTGRES_PORT = 5432
POSTGRES_USER = "demo"
LOG_TAIL_BYTES = 16384
API_ADDRESS_LOG = re.compile(r"^.*API listening on 127\.0\.0\.1:([1-9][0-9]{0,4})$", re.MULTILINE)
POSTGRES_READY_LOG = re.compile(r"^.*database system is ready to accept connections$", re.MULTILINE)


class DemoError(RuntimeError):
    pass


class StopRequested(Exception):
    pass


class Demo:
    def __init__(self, stop):
        self.stop = stop
        # A short path keeps the private socket under the macOS Unix socket limit.
        self.directory = Path(tempfile.mkdtemp(prefix="lately-demo-", dir="/tmp"))
        self.data = self.directory / "db"
        self.socket_dir = self.directory / "s"
        self.postgres = None
        self.server = None
        self.keep_directory = False

    def check_stop(self):
        if self.stop.requested:
            raise StopRequested

    def start_process(self, arguments, env, log):
        self.check_stop()
        with log.open("wb") as output:
            return subprocess.Popen(
                arguments, cwd=ROOT, env=env, stdin=subprocess.DEVNULL,
                stdout=output, stderr=output, start_new_session=True,
            )

    def run_tool(self, arguments, env, log, label, timeout):
        process = self.start_process(arguments, env, log)
        deadline = monotonic() + timeout
        try:
            while process.poll() is None:
                self.check_stop()
                if monotonic() >= deadline:
                    raise DemoError(f"{label}: превышено время ожидания")
                sleep(0.1)
            if process.returncode:
                raise DemoError(f"{label} завершился с кодом {process.returncode}\n{log_tail(log)}")
        finally:
            if process.poll() is None:
                try:
                    # Stop the private build/bootstrap group, including helper processes.
                    try:
                        os.killpg(process.pid, signal.SIGKILL)
                    except ProcessLookupError:
                        pass
                    process.wait(timeout=5)
                except (OSError, subprocess.TimeoutExpired) as error:
                    self.keep_directory = True
                    raise DemoError(f"{label}: не удалось завершить процесс {process.pid}") from error

    def wait_for_log(self, process, log, pattern, label, timeout):
        deadline = monotonic() + timeout
        while monotonic() < deadline:
            self.check_stop()
            if process.poll() is not None:
                break
            match = pattern.search(log_tail(log))
            if match:
                return match
            sleep(0.1)
        raise DemoError(f"{label} не запустился\n{log_tail(log)}")

    def run(self):
        postgres_env = {"PATH": os.environ.get("PATH", os.defpath), "LC_ALL": "C"}
        build_env = {name: os.environ[name] for name in ("PATH", "HOME", "GOCACHE", "GOMODCACHE")
                     if name in os.environ}
        build_env.update(GOENV="off", GOWORK="off", GOTOOLCHAIN="local")
        binary = self.directory / "server"
        self.run_tool(["go", "build", "-o", binary, "./cmd/server"], build_env,
                      self.directory / "build.log", "Сборка API", 180)

        self.socket_dir.mkdir(mode=0o700)
        self.run_tool(["initdb", "-D", self.data, "--username=" + POSTGRES_USER, "--encoding=UTF8",
                       "--locale=C", "--auth-local=trust", "--auth-host=reject"],
                      postgres_env, self.directory / "initdb.log", "initdb", 30)
        postgres_log = self.directory / "postgres.log"
        self.postgres = self.start_process(
            ["postgres", "-D", self.data, "-k", self.socket_dir, "-p", str(POSTGRES_PORT),
             "-c", "listen_addresses=", "-c", "unix_socket_permissions=0700"], postgres_env, postgres_log,
        )
        self.wait_for_log(self.postgres, postgres_log, POSTGRES_READY_LOG, "PostgreSQL", 20)

        credential = secrets.token_urlsafe(32)
        token_file = self.directory / "token"
        with os.fdopen(os.open(token_file, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600),
                       "w", encoding="ascii") as output:
            os.fchmod(output.fileno(), 0o600)
            output.write(credential + "\n")
        database_options = urlencode({
            "host": str(self.socket_dir), "port": POSTGRES_PORT, "user": POSTGRES_USER,
            "sslmode": "disable", "timezone": "UTC", "passfile": str(self.directory / "no-passfile"),
        })
        server_log = self.directory / "server.log"
        self.server = self.start_process([binary], {
            "DAILY_DATABASE_URL": f"postgresql:///postgres?{database_options}",
            "DAILY_HTTP_ADDR": LOCAL_HOST + ":0",
            "DAILY_AUTH_MODE": "development",
            "DAILY_DEV_TOKEN": credential,
        }, server_log)
        match = self.wait_for_log(self.server, server_log, API_ADDRESS_LOG, "API Lately", 20)
        port = int(match[1])
        if port > 65535:
            raise DemoError("API Lately сообщил неверный порт")
        self.seed(port, credential)
        self.check_stop()
        print(f"API: http://{LOCAL_HOST}:{port}\nКлюч для входа: {token_file}", flush=True)

        while not self.stop.requested:
            if self.server.poll() is not None:
                raise DemoError(f"API Lately завершился\n{log_tail(server_log)}")
            if self.postgres.poll() is not None:
                raise DemoError(f"PostgreSQL завершился\n{log_tail(postgres_log)}")
            sleep(0.2)

    def seed(self, port, credential):
        def request(method, path, expected_status, payload=None, token=None, operation=None):
            self.check_stop()
            return demo_request(port, method, path, expected_status, payload, token, operation)

        session = request("POST", "/v1/auth/sessions", 201, {"credential": credential})
        token = session.get("access_token")
        if not isinstance(token, str) or not token:
            raise DemoError("API Lately не вернул токен демо-сессии")
        today = date.today()
        yesterday = today - timedelta(days=1)
        yogurt = request("POST", "/v1/meals", 201, {
            "name": "Демо: йогурт", "date": today.isoformat(), "grams": 150, "protein_mg_per_100g": 12000,
        }, token, "demo-yogurt")
        meal_id = yogurt.get("id")
        if not isinstance(meal_id, str) or not re.fullmatch(r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}", meal_id):
            raise DemoError("API Lately не вернул ID демо-записи")
        request("PATCH", f"/v1/meals/{meal_id}/portion", 200, {"grams": 125, "revision": 1},
                token, "demo-yogurt-portion")
        request("POST", "/v1/meals", 201, {"name": "Демо: яблоко", "date": yesterday.isoformat(), "grams": 180},
                token, "demo-apple")
        request("POST", "/v1/meals", 201, {
            "name": "Демо: творог", "date": yesterday.isoformat(), "grams": 100, "protein_mg_per_100g": 17000,
        }, token, "demo-cottage-cheese")
        request("DELETE", "/v1/auth/session", 204, token=token)

    def close(self):
        failure = False
        if self.server is not None:
            failure |= not stop_process(self.server, "API Lately", ((signal.SIGTERM, 8), (signal.SIGKILL, 5)))
        if self.postgres is not None:
            # PostgreSQL coordinates its own children, including immediate shutdown.
            failure |= not stop_process(self.postgres, "PostgreSQL", ((signal.SIGINT, 8), (signal.SIGQUIT, 10)))
            failure |= (self.data / "postmaster.pid").exists()
        if self.keep_directory or failure:
            print(f"Не удалось подтвердить остановку. Временный каталог: {self.directory}", file=sys.stderr)
            return False
        try:
            shutil.rmtree(self.directory)
        except OSError as error:
            print(f"Не удалось удалить временный каталог {self.directory}: {error}", file=sys.stderr)
            return False
        return True


def log_tail(path):
    with path.open("rb") as stream:
        stream.seek(max(0, stream.seek(0, os.SEEK_END) - LOG_TAIL_BYTES))
        return stream.read(LOG_TAIL_BYTES).decode("utf-8", errors="replace").strip()


def stop_process(process, name, attempts):
    for how, timeout in attempts:
        try:
            process.send_signal(how)
        except OSError as error:
            print(f"{name}: не удалось отправить {how.name} процессу {process.pid}: {error}", file=sys.stderr)
        try:
            process.wait(timeout=timeout)
            return True
        except subprocess.TimeoutExpired:
            continue
    return False


def demo_request(port, method, path, expected_status, payload, token, operation):
    headers = {}
    body = None
    if payload is not None:
        headers["Content-Type"] = "application/json"
        body = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    if token is not None:
        headers["Authorization"] = f"Bearer {token}"
    if operation is not None:
        headers["Idempotency-Key"] = operation
    connection = HTTPConnection(LOCAL_HOST, port, timeout=3)
    try:
        connection.request(method, path, body, headers)
        with connection.getresponse() as response:
            if response.status != expected_status:
                raise DemoError(f"{method} {path}: ожидался HTTP {expected_status}, получен {response.status}")
            if expected_status == 204:
                return None
            raw = response.read(16385)
            if len(raw) > 16384:
                raise DemoError(f"{method} {path}: слишком большой ответ API")
            result = json.loads(raw)
            if not isinstance(result, dict):
                raise DemoError(f"{method} {path}: неожиданный формат ответа API")
            return result
    except (HTTPException, OSError, UnicodeError, json.JSONDecodeError) as error:
        raise DemoError(f"{method} {path}: не удалось получить ответ API") from error
    finally:
        connection.close()


def main():
    stop = SimpleNamespace(requested=False)

    def request_stop(_signum, _frame):
        stop.requested = True

    for signum in (signal.SIGINT, signal.SIGTERM):
        signal.signal(signum, request_stop)
    demo = None
    status = 0
    try:
        for tool in ("go", "initdb", "postgres"):
            if shutil.which(tool) is None:
                raise DemoError(f"Нужен {tool} в PATH")
        demo = Demo(stop)
        demo.run()
    except StopRequested:
        pass
    except (DemoError, OSError) as error:
        print(error, file=sys.stderr)
        status = 1
    finally:
        if demo is not None and not demo.close():
            status = 1
    return status


if __name__ == "__main__":
    sys.exit(main())
