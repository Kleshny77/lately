#!/usr/bin/env python3
"""Run an isolated Lately API with synthetic meal history."""

import argparse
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
WEB_ROOT = ROOT / "web"
LOCAL_HOST = "127.0.0.1"
WEB_PORT = 5174
POSTGRES_PORT = 5432
POSTGRES_USER = "demo"
LOG_TAIL_BYTES = 16384
API_ADDRESS_LOG = re.compile(r"^.*API listening on 127\.0\.0\.1:([1-9][0-9]{0,4})$", re.MULTILINE)
POSTGRES_READY_LOG = re.compile(r"^.*database system is ready to accept connections$", re.MULTILINE)
WEB_READY_LOG = re.compile(r"^Lately web ready$", re.MULTILINE)
MEAL_ID = re.compile(r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}")

# Keep the repository's proxy rules, but don't load a developer's .env files.
START_WEB = """
import { createServer } from "vite";

const [host, port, cacheDir] = process.argv.slice(1);
const vite = await createServer({
    configFile: "vite.config.mjs",
    cacheDir,
    envDir: false,
    server: { host, port: Number(port), strictPort: true },
});
try {
    await vite.listen();
} catch (error) {
    await vite.close();
    throw error;
}
console.log("Lately web ready");
"""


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
        self.web = None
        self.keep_directory = False

    def check_stop(self):
        if self.stop.requested:
            raise StopRequested

    def start_process(self, arguments, env, log, cwd=ROOT):
        self.check_stop()
        with log.open("wb") as output:
            return subprocess.Popen(
                arguments, cwd=cwd, env=env, stdin=subprocess.DEVNULL,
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

    def run(self, web_node, check=False):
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
        today, yesterday = self.seed(port, credential)
        if check:
            return verify_demo(self.request_for(port), credential, today, yesterday)
        addresses = [f"API: http://{LOCAL_HOST}:{port}", f"Ключ для входа: {token_file}"]
        web_log = self.directory / "web.log"
        if web_node is not None:
            self.start_web(web_node, port, web_log)
            addresses.append(f"Веб: http://{LOCAL_HOST}:{WEB_PORT}")
        self.check_stop()
        print("\n".join(addresses), flush=True)

        while not self.stop.requested:
            if self.web is not None and self.web.poll() is not None:
                raise DemoError(f"Веб Lately завершился\n{log_tail(web_log)}")
            if self.server.poll() is not None:
                raise DemoError(f"API Lately завершился\n{log_tail(server_log)}")
            if self.postgres.poll() is not None:
                raise DemoError(f"PostgreSQL завершился\n{log_tail(postgres_log)}")
            sleep(0.2)

    def start_web(self, node, api_port, log):
        self.web = self.start_process(
            [node, "--input-type=module", "--eval", START_WEB, "--", LOCAL_HOST, str(WEB_PORT),
             self.directory / "vite-cache"],
            # Vite closes on stdin EOF outside CI. Here the parent owns its lifetime.
            {"CI": "true", "LATELY_WEB_API_PORT": str(api_port)},
            log, cwd=WEB_ROOT,
        )
        self.wait_for_log(self.web, log, WEB_READY_LOG, "Веб Lately", 20)

    def request_for(self, port):
        def request(method, path, expected_status, payload=None, token=None, operation=None, *, response_type=dict):
            self.check_stop()
            return demo_request(port, method, path, expected_status, payload, token, operation, response_type=response_type)

        return request

    def seed(self, port, credential):
        request = self.request_for(port)
        token = sign_in(request, credential)
        seed_date = date.today()
        today = seed_date.isoformat()
        yesterday = (seed_date - timedelta(days=1)).isoformat()
        yogurt = request("POST", "/v1/meals", 201, {
            "name": "Демо: йогурт", "date": today, "grams": 150, "protein_mg_per_100g": 12000,
        }, token, "demo-yogurt")
        meal_id = yogurt.get("id")
        if not isinstance(meal_id, str) or MEAL_ID.fullmatch(meal_id) is None:
            raise DemoError("API Lately не вернул ID демо-записи")
        request("PATCH", f"/v1/meals/{meal_id}/portion", 200, {"grams": 125, "revision": 1},
                token, "demo-yogurt-portion")
        request("POST", "/v1/meals", 201, {"name": "Демо: яблоко", "date": yesterday, "grams": 180},
                token, "demo-apple")
        request("POST", "/v1/meals", 201, {
            "name": "Демо: творог", "date": yesterday, "grams": 100, "protein_mg_per_100g": 17000,
        }, token, "demo-cottage-cheese")
        request("DELETE", "/v1/auth/session", 204, token=token)
        return today, yesterday

    def close(self):
        failure = False
        if self.web is not None:
            failure |= not stop_web_process(self.web)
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


def stop_web_process(process):
    # Node and its helpers live in the group created by start_new_session.
    for how in (signal.SIGTERM, signal.SIGKILL):
        try:
            os.killpg(process.pid, how)
        except ProcessLookupError:
            pass
        except OSError as error:
            print(f"Веб Lately: не удалось отправить {how.name} группе {process.pid}: {error}", file=sys.stderr)

        deadline = monotonic() + 5
        while monotonic() < deadline:
            process.poll()  # Reap the leader before checking that the group is gone.
            try:
                os.killpg(process.pid, 0)
            except ProcessLookupError:
                return True
            except OSError as error:
                print(f"Веб Lately: не удалось проверить завершение группы {process.pid}: {error}", file=sys.stderr)
                break
            sleep(0.1)
    return False


def find_web_node():
    node = shutil.which("node")
    if node is None:
        raise DemoError("Для --web нужен Node.js 24 LTS в PATH")
    modules = WEB_ROOT / "node_modules"
    for path in ("vite/bin/vite.js", "react/package.json", "react-dom/package.json"):
        if not (modules / path).is_file():
            raise DemoError("Для --web сначала выполните npm --prefix web ci")
    return Path(node).resolve()


def demo_request(port, method, path, expected_status, payload, token, operation, *, response_type=dict):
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
            if not isinstance(result, response_type):
                raise DemoError(f"{method} {path}: неожиданный формат ответа API")
            return result
    except (HTTPException, OSError, ValueError) as error:
        raise DemoError(f"{method} {path}: не удалось получить ответ API") from error
    finally:
        connection.close()


def sign_in(request, credential, *, expected_account=None):
    session = request("POST", "/v1/auth/sessions", 201, {"credential": credential})
    if expected_account is not None:
        require_fields(session, {"account_id": expected_account}, "API вернул другой аккаунт демостенда")
    token = session.get("access_token")
    if not isinstance(token, str) or not token:
        raise DemoError("API Lately не вернул токен демо-сессии")
    return token


def require_fields(value, expected, message):
    if not isinstance(value, dict) or any(
        key not in value or type(value[key]) is not type(wanted) or value[key] != wanted
        for key, wanted in expected.items()
    ):
        raise DemoError(message)


def verify_demo(request, credential, today, yesterday):
    token = sign_in(request, credential, expected_account="local-development")
    snapshot_path = "/v1/sync/snapshot"
    snapshot = request("GET", snapshot_path, 200, token=token)
    require_fields(snapshot, {"cursor": "4"}, "Курсор демо-истории должен учитывать три создания и одну правку")
    meals = snapshot.get("meals")
    if not isinstance(meals, list) or len(meals) != 3:
        raise DemoError("Демо-история должна содержать ровно три записи")
    by_name = {}
    ids = set()
    for meal in meals:
        if not isinstance(meal, dict) or not isinstance(meal.get("name"), str):
            raise DemoError("Демо-история содержит некорректную запись")
        name, identifier = meal["name"], meal.get("id")
        if not isinstance(identifier, str) or MEAL_ID.fullmatch(identifier) is None or identifier in ids or name in by_name:
            raise DemoError("Демо-история содержит повторяющуюся запись или некорректный ID")
        by_name[name] = meal
        ids.add(identifier)

    for name, day, grams, revision, density, protein in (
        ("Демо: йогурт", today, 125, 2, 12000, 15000),
        ("Демо: яблоко", yesterday, 180, 1, None, None),
        ("Демо: творог", yesterday, 100, 1, 17000, 17000),
    ):
        require_fields(by_name.get(name), {
            "date": day, "grams": grams, "revision": revision, "protein_mg_per_100g": density, "protein_mg": protein,
        }, f"Демо-история расходится с ожидаемыми полями записи «{name}»")

    yogurt_id = by_name["Демо: йогурт"]["id"]
    history = request("GET", f"/v1/meals/{yogurt_id}/revisions", 200, token=token, response_type=list)
    if not isinstance(history, list) or len(history) != 2:
        raise DemoError("История йогурта должна содержать ровно две ревизии")
    for entry, (revision, grams, protein) in zip(history, ((1, 150, 18000), (2, 125, 15000))):
        require_fields(entry, {
            "id": yogurt_id, "name": "Демо: йогурт", "date": today, "revision": revision, "grams": grams,
            "protein_mg_per_100g": 12000, "protein_mg": protein,
        }, "История йогурта расходится с ожидаемыми ревизиями")

    for day, count, total in ((today, 1, 15000), (yesterday, 2, 17000)):
        summary = request("GET", f"/v1/nutrition/days/{day}", 200, token=token)
        require_fields(summary, {
            "date": day, "meal_count": count, "meals_with_protein": 1, "known_protein_mg": total,
        }, "Дневная сводка демостенда расходится с ожидаемыми значениями")
        require_fields(summary.get("total_protein_mg"), {
            "min": total, "max": total,
        }, "Диапазон белка в дневной сводке расходится с ожидаемым итогом")
    request("DELETE", "/v1/auth/session", 204, token=token)
    request("GET", snapshot_path, 401, token=token)
    return {"status": "ok", "meal_count": len(meals), "history_revision_count": len(history), "day_count": 2}


def main(argv=None):
    parser = argparse.ArgumentParser(description="Локальный демостенд Lately")
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument("--web", action="store_true", help="открыть веб на http://127.0.0.1:5174")
    modes.add_argument("--check", action="store_true", help="проверить чтение демо-данных и остановить стенд")
    options = parser.parse_args(argv)
    stop = SimpleNamespace(requested=False)

    def request_stop(_signum, _frame):
        stop.requested = True

    for signum in (signal.SIGINT, signal.SIGTERM):
        signal.signal(signum, request_stop)
    demo = None
    status = 0
    report = None
    try:
        web_node = find_web_node() if options.web else None
        for tool in ("go", "initdb", "postgres"):
            if shutil.which(tool) is None:
                raise DemoError(f"Нужен {tool} в PATH")
        demo = Demo(stop)
        report = demo.run(web_node, check=options.check)
    except StopRequested:
        stop.requested = True
    except (DemoError, OSError) as error:
        print(error, file=sys.stderr)
        status = 1
    finally:
        if demo is not None and not demo.close():
            status = 1
    if options.check and status == 0:
        if stop.requested:
            print("Проверка демостенда прервана", file=sys.stderr)
            return 1
        print(json.dumps(report), flush=True)
    return status


if __name__ == "__main__":
    sys.exit(main())
