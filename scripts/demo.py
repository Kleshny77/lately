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

if __name__ == "__main__":
    sys.dont_write_bytecode = True


ROOT = Path(__file__).resolve().parents[1]
WEB_ROOT = ROOT / "web"
LOCAL_HOST = "127.0.0.1"
WEB_PORT = 5174
POSTGRES_PORT = 5432
POSTGRES_USER = "demo"
API_STOP_ATTEMPTS = ((signal.SIGTERM, 8), (signal.SIGKILL, 5))
POSTGRES_STOP_ATTEMPTS = ((signal.SIGINT, 8), (signal.SIGQUIT, 10))
LOG_TAIL_BYTES = 16384
API_ADDRESS_LOG = re.compile(r"^.*API listening on 127\.0\.0\.1:([1-9][0-9]{0,4})$", re.MULTILINE)
POSTGRES_READY_LOG = re.compile(r"^.*database system is ready to accept connections$", re.MULTILINE)
WEB_READY_LOG = re.compile(r"^Lately web ready$", re.MULTILINE)
MEAL_ID = re.compile(r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}")
RESPONSE_LIMIT_BYTES = 16384
SNAPSHOT_PATH = "/v1/sync/snapshot"
YOGURT_NAME = "Демо: йогурт"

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
    def __init__(self, stop, *, api_port=0):
        self.stop = stop
        self.api_port = api_port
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

    def start_backend(self, *, wal_segment_size_mb=None):
        postgres_env = {"PATH": os.environ.get("PATH", os.defpath), "LC_ALL": "C"}
        build_env = {name: os.environ[name] for name in ("PATH", "HOME", "GOCACHE", "GOMODCACHE")
                     if name in os.environ}
        build_env.update(GOENV="off", GOWORK="off", GOTOOLCHAIN="local")
        binary = self.directory / "server"
        self.run_tool(["go", "build", "-o", binary, "./cmd/server"], build_env,
                      self.directory / "build.log", "Сборка API", 180)

        self.socket_dir.mkdir(mode=0o700)
        initdb = ["initdb", "-D", self.data, "--username=" + POSTGRES_USER, "--encoding=UTF8",
                  "--locale=C", "--auth-local=trust", "--auth-host=reject"]
        if wal_segment_size_mb is not None:
            initdb.append(f"--wal-segsize={wal_segment_size_mb}")
        self.run_tool(initdb, postgres_env, self.directory / "initdb.log", "initdb", 30)
        self.start_postgres(postgres_env, self.directory / "postgres.log")

        credential = secrets.token_urlsafe(32)
        with os.fdopen(os.open(self.directory / "token", os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600),
                       "w", encoding="ascii") as output:
            os.fchmod(output.fileno(), 0o600)
            output.write(credential + "\n")
        port = self.start_api(binary, credential, self.directory / "server.log")
        return port, binary, credential, postgres_env

    def run(self, web_node, check=False, *, check_meal_import=False, check_linked_import=False):
        port, binary, credential, postgres_env = self.start_backend()
        if check_meal_import or check_linked_import:
            def restart():
                restarted_port = self.restart_backend(binary, credential, postgres_env)
                return self.request_for(restarted_port)

            verify = verify_demo_linked_import if check_linked_import else verify_demo_meal_import
            return verify(self.request_for(port), credential, restart)
        today, yesterday = self.seed(port, credential)
        web_log = self.directory / "web.log"
        if web_node is not None:
            self.start_web(web_node, port, web_log)
        if check:
            web_request = None
            if web_node is not None:
                self.check_stop()
                verify_web_page(WEB_PORT)
                web_request = self.request_for(WEB_PORT)
            return verify_demo(self.request_for(port), credential, today, yesterday, web_request=web_request)
        addresses = [f"API: http://{LOCAL_HOST}:{port}", f"Ключ для входа: {self.directory / 'token'}"]
        if web_node is not None:
            addresses.append(f"Веб: http://{LOCAL_HOST}:{WEB_PORT}")
        self.check_stop()
        print("\n".join(addresses), flush=True)

        while not self.stop.requested:
            if self.web is not None and self.web.poll() is not None:
                raise DemoError(f"Веб Lately завершился\n{log_tail(web_log)}")
            if self.server.poll() is not None:
                raise DemoError(f"API Lately завершился\n{log_tail(self.directory / 'server.log')}")
            if self.postgres.poll() is not None:
                raise DemoError(f"PostgreSQL завершился\n{log_tail(self.directory / 'postgres.log')}")
            sleep(0.2)

    def start_postgres(self, env, log):
        self.postgres = self.start_process(
            ["postgres", "-D", self.data, "-k", self.socket_dir, "-p", str(POSTGRES_PORT),
             "-c", "listen_addresses=", "-c", "unix_socket_permissions=0700"], env, log,
        )
        self.wait_for_log(self.postgres, log, POSTGRES_READY_LOG, "PostgreSQL", 20)

    def start_api(self, binary, credential, log):
        database_options = urlencode({
            "host": str(self.socket_dir), "port": POSTGRES_PORT, "user": POSTGRES_USER,
            "sslmode": "disable", "timezone": "UTC", "passfile": str(self.directory / "no-passfile"),
        })
        address = f"{LOCAL_HOST}:{self.api_port}"
        self.server = self.start_process([binary], {
            "DAILY_DATABASE_URL": f"postgresql:///postgres?{database_options}",
            "DAILY_HTTP_ADDR": address,
            "DAILY_AUTH_MODE": "development",
            "DAILY_DEV_TOKEN": credential,
        }, log)
        label = f"API Lately на {address}" if self.api_port else "API Lately"
        match = self.wait_for_log(self.server, log, API_ADDRESS_LOG, label, 20)
        port = int(match[1])
        if port > 65535:
            raise DemoError("API Lately сообщил неверный порт")
        if self.api_port and port != self.api_port:
            raise DemoError(f"API Lately сообщил порт {port} вместо заданного {self.api_port}")
        return port

    def restart_backend(self, binary, credential, postgres_env):
        self.check_stop()
        if self.server is None or self.postgres is None or not self.stop_backend(graceful=True):
            raise DemoError("Не удалось штатно остановить API и PostgreSQL перед перезапуском")
        self.start_postgres(postgres_env, self.directory / "postgres-restart.log")
        return self.start_api(binary, credential, self.directory / "server-restart.log")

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

    def stop_backend(self, *, graceful=False):
        if self.server is not None and stop_process(self.server, "API Lately", API_STOP_ATTEMPTS, graceful=graceful):
            self.server = None
        if graceful and self.server is not None:
            return False
        if self.postgres is not None and stop_process(
            self.postgres, "PostgreSQL", POSTGRES_STOP_ATTEMPTS, graceful=graceful,
        ) and not (self.data / "postmaster.pid").exists():
            self.postgres = None
        return self.server is None and self.postgres is None

    def close(self):
        failure = self.web is not None and not stop_web_process(self.web)
        failure |= not self.stop_backend()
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


def stop_process(process, name, attempts, *, graceful=False):
    if graceful:
        if process.poll() is not None:
            return False
        attempts = attempts[:1]
    for how, timeout in attempts:
        try:
            process.send_signal(how)
        except OSError as error:
            print(f"{name}: не удалось отправить {how.name} процессу {process.pid}: {error}", file=sys.stderr)
            if graceful:
                return False
        try:
            returncode = process.wait(timeout=timeout)
            return not graceful or returncode == 0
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
            raw = response.read(RESPONSE_LIMIT_BYTES + 1)
            if len(raw) > RESPONSE_LIMIT_BYTES:
                raise DemoError(f"{method} {path}: слишком большой ответ API")
            result = json.loads(raw)
            if not isinstance(result, response_type):
                raise DemoError(f"{method} {path}: неожиданный формат ответа API")
            return result
    except (HTTPException, OSError, ValueError) as error:
        raise DemoError(f"{method} {path}: не удалось получить ответ API") from error
    finally:
        connection.close()


def verify_web_page(port):
    connection = HTTPConnection(LOCAL_HOST, port, timeout=3)
    try:
        connection.request("GET", "/")
        with connection.getresponse() as response:
            if response.status != 200:
                raise DemoError(f"Веб-страница демостенда: ожидался HTTP 200, получен {response.status}")
            content_type = response.getheader("Content-Type", "").partition(";")[0].strip().lower()
            if content_type != "text/html":
                raise DemoError("Веб-страница демостенда должна возвращать HTML")
            page = response.read(RESPONSE_LIMIT_BYTES + 1)
            markers = (
                b'<div id="root">',
                b'<script type="module" src="/@vite/client">',
                b'<script type="module" src="/src/main.tsx">',
            )
            if len(page) > RESPONSE_LIMIT_BYTES or any(marker not in page for marker in markers):
                raise DemoError("Веб-страница демостенда не содержит ожидаемую точку входа")
    except (HTTPException, OSError, ValueError) as error:
        raise DemoError("Не удалось получить веб-страницу демостенда") from error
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


def read_demo_snapshot(request, token, today, yesterday, *, cursor="4", yogurt=(125, 2, 15000)):
    snapshot = request("GET", SNAPSHOT_PATH, 200, token=token)
    require_fields(snapshot, {"cursor": cursor}, "Курсор демо-истории расходится с ожидаемым состоянием")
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

    yogurt_grams, yogurt_revision, yogurt_protein = yogurt
    for name, day, grams, revision, density, protein in (
        (YOGURT_NAME, today, yogurt_grams, yogurt_revision, 12000, yogurt_protein),
        ("Демо: яблоко", yesterday, 180, 1, None, None),
        ("Демо: творог", yesterday, 100, 1, 17000, 17000),
    ):
        require_fields(by_name.get(name), {
            "date": day, "grams": grams, "revision": revision, "protein_mg_per_100g": density, "protein_mg": protein,
        }, f"Демо-история расходится с ожидаемыми полями записи «{name}»")
    return by_name


def verify_demo(request, credential, today, yesterday, *, web_request=None):
    token = sign_in(request, credential, expected_account="local-development")
    meals = read_demo_snapshot(request, token, today, yesterday)
    yogurt_id = meals[YOGURT_NAME]["id"]
    history = request("GET", f"/v1/meals/{yogurt_id}/revisions", 200, token=token, response_type=list)
    if not isinstance(history, list) or len(history) != 2:
        raise DemoError("История йогурта должна содержать ровно две ревизии")
    for entry, (revision, grams, protein) in zip(history, ((1, 150, 18000), (2, 125, 15000))):
        require_fields(entry, {
            "id": yogurt_id, "name": YOGURT_NAME, "date": today, "revision": revision, "grams": grams,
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
    verify_session_revoked(request, token)
    report = {"status": "ok", "meal_count": len(meals), "history_revision_count": len(history), "day_count": 2}
    if web_request is not None:
        verify_web_proxy(web_request, credential, today, yesterday, yogurt_id)
        report["web_verified"] = True
    return report


def verify_web_proxy(request, credential, today, yesterday, yogurt_id):
    token = sign_in(request, credential, expected_account="local-development")
    meals = read_demo_snapshot(request, token, today, yesterday)
    require_fields(meals[YOGURT_NAME], {"id": yogurt_id}, "Веб-прокси открыл другой демостенд")
    corrected = request("PATCH", f"/v1/meals/{yogurt_id}/portion", 200, {
        "grams": 110, "revision": 2,
    }, token, "demo-web-yogurt-portion")
    expected = {
        "id": yogurt_id, "name": YOGURT_NAME, "date": today, "grams": 110, "revision": 3,
        "protein_mg_per_100g": 12000, "protein_mg": 13200,
    }
    require_fields(corrected, expected, "Веб-прокси вернул неожиданный результат правки порции")
    meals = read_demo_snapshot(request, token, today, yesterday, cursor="5", yogurt=(110, 3, 13200))
    require_fields(meals[YOGURT_NAME], {"id": yogurt_id}, "Повторное чтение через веб-прокси открыло другую запись")
    verify_session_revoked(request, token)


def verify_session_revoked(request, token):
    request("DELETE", "/v1/auth/session", 204, token=token)
    request("GET", SNAPSHOT_PATH, 401, token=token)


def verify_demo_meal_import(request, credential, restart):
    from demo_meal_import import (
        AuditError, expect, prepare_plan, verify_first_attempt, verify_partial_snapshot, verify_retry,
    )

    try:
        candidates = prepare_plan()
        first_token = sign_in(request, credential, expected_account="local-development")
        first = verify_first_attempt(request, first_token, candidates[0])
        verify_session_revoked(request, first_token)
        request = restart()
        token = sign_in(request, credential, expected_account="local-development")
        if token == first_token:
            raise DemoError("Для повтора импорта ожидалась новая сессия.")
        verify_partial_snapshot(request, token, first)
        retry = prepare_plan()
        expect(retry, candidates, "После перезапуска изменились команды или ключи повтора импорта.")
        report = verify_retry(request, token, retry, first)
        verify_session_revoked(request, token)
        return {**report, "restart_verified": True}
    except AuditError as error:
        raise DemoError(str(error)) from None


def verify_demo_linked_import(request, credential, restart):
    from demo_linked_import import AuditError, apply_chain, expect, prepare_plan, verify_destination, verify_original

    try:
        commands, attachment = prepare_plan()
        first_token = sign_in(request, credential, expected_account="local-development")
        expect(request("GET", SNAPSHOT_PATH, 200, token=first_token), {"cursor": "0", "meals": []},
               "Для связанного импорта нужен пустой демостенд.")
        initial = apply_chain(request, first_token, commands)
        verify_destination(request, first_token, initial)
        verify_session_revoked(request, first_token)

        request = restart()
        token = sign_in(request, credential, expected_account="local-development")
        if token == first_token:
            raise DemoError("Для повтора связанного импорта ожидалась новая сессия.")
        verify_destination(request, token, initial)
        retry_commands, retry_attachment = prepare_plan()
        expect(retry_commands, commands, "После перезапуска изменились команды или ключи связанного импорта.")
        expect(retry_attachment, attachment, "После перезапуска изменился исходный оригинал.")
        replayed = apply_chain(request, token, retry_commands, prior=initial)
        verify_destination(request, token, replayed)
        verify_session_revoked(request, token)
        meal = replayed["meal"]
        return {**verify_original(retry_attachment, meal["id"]), "date": meal["date"], "consumed_at": meal["consumed_at"]}
    except AuditError as error:
        raise DemoError(str(error)) from None


def parse_api_port(value):
    digits = value.lstrip("0")
    if re.fullmatch(r"[1-9][0-9]{0,4}", digits):
        port = int(digits)
        if port <= 65535:
            return port
    raise argparse.ArgumentTypeError("порт API должен быть целым числом от 1 до 65535")


def main(argv=None):
    parser = argparse.ArgumentParser(description="Локальный демостенд Lately")
    parser.add_argument("--api-port", type=parse_api_port, default=0, metavar="PORT", help="задать порт API на 127.0.0.1")
    parser.add_argument("--web", action="store_true", help="запустить веб на http://127.0.0.1:5174")
    parser.add_argument("--check", action="store_true", help="проверить демостенд и остановить запущенные процессы")
    parser.add_argument("--check-meal-import", action="store_true", help="проверить повтор импорта после перезапуска")
    parser.add_argument("--check-linked-import", action="store_true", help="проверить связанный импорт приёма, остатка и оригинала")
    options = parser.parse_args(argv)
    if options.check_linked_import and (options.check or options.web or options.check_meal_import):
        parser.error("--check-linked-import запускается отдельно")
    if options.check_meal_import and (options.check or options.web):
        parser.error("--check-meal-import запускается отдельно")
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
        demo = Demo(stop, api_port=options.api_port)
        if options.check_linked_import:
            report = demo.run(web_node, check_linked_import=True)
        elif options.check_meal_import:
            report = demo.run(web_node, check_meal_import=True)
        else:
            report = demo.run(web_node, check=options.check)
    except StopRequested:
        stop.requested = True
    except (DemoError, OSError) as error:
        print(error, file=sys.stderr)
        status = 1
    finally:
        if demo is not None and not demo.close():
            status = 1
    if (options.check or options.check_meal_import or options.check_linked_import) and status == 0:
        if stop.requested:
            print("Проверка демостенда прервана", file=sys.stderr)
            return 1
        print(json.dumps(report), flush=True)
    return status


if __name__ == "__main__":
    sys.exit(main())
