"""Verify Android wellbeing writes against a disposable Go/PostgreSQL backend."""

from contextlib import closing
from http.client import HTTPConnection
import json
import subprocess
from threading import Event, Lock
from urllib.parse import urlsplit

from demo import POSTGRES_PORT, POSTGRES_USER, sign_in, verify_session_revoked


DAY = "/v1/wellbeing/days/2024-02-29"
NEIGHBOR = "/v1/wellbeing/days/2024-03-01"
CONTROL = "/__wellbeing_smoke/"


class WellbeingRelay:
    def __init__(self, backend_port, demo, credential):
        self.backend_port = backend_port
        self.demo = demo
        self.credential = credential
        self.waiting = Event()
        self.release = Event()
        self.truncated = Event()
        self.lock = Lock()
        self.reads = []
        self.writes = []
        self.sign_outs = []

    def handle(self, handler):
        route = urlsplit(handler.path).path
        if route.startswith(CONTROL):
            self.control(handler, route.removeprefix(CONTROL))
            return

        length = int(handler.headers.get("Content-Length", "0"))
        raw = handler.rfile.read(length) if length else None
        headers = {key: handler.headers[key] for key in ("Authorization", "Content-Type") if key in handler.headers}
        with closing(HTTPConnection("127.0.0.1", self.backend_port, timeout=8)) as backend:
            backend.request(handler.command, handler.path, raw, headers)
            with backend.getresponse() as response:
                status, mime, body = response.status, response.getheader("Content-Type"), response.read()

        truncate = False
        with self.lock:
            if handler.command == "PUT" and route.startswith(DAY + "/entries/"):
                truncate = status == 201 and not self.writes
                self.writes.append((handler.path, raw, status, json.loads(body)))
            if handler.command == "GET" and route.startswith("/v1/wellbeing/days/"):
                self.reads.append((route, status))
            if handler.command == "DELETE" and route == "/v1/auth/session":
                self.sign_outs.append(status)

        if truncate:
            self.waiting.set()
            if not self.release.wait(timeout=20):
                handler.respond(504)
                return
        try:
            handler.respond(status, body, mime, truncate=truncate)
            if truncate:
                self.truncated.set()
        except (BrokenPipeError, ConnectionResetError):
            pass

    def control(self, handler, action):
        if handler.command == "POST" and action == "release" and self.waiting.is_set():
            self.release.set()
            handler.respond(204)
        elif handler.command == "GET" and action == "status":
            with self.lock:
                receipts = [item["id"] for _, _, status, item in self.writes[1:] if status in (200, 201)]
            body = json.dumps({"waiting": self.waiting.is_set(), "entries": receipts}).encode()
            handler.respond(200, body, "application/json")
        else:
            handler.respond(404)

    def verify(self):
        if [status for _, _, status, _ in self.writes] != [201, 200, 201] or not self.truncated.is_set():
            raise RuntimeError("Ожидались оборванный ответ 201, точный повтор с 200 и вторая запись с 201.")
        first, retry, second = self.writes
        entries = [first[3], second[3]]
        if (first[:2] != retry[:2] or first[3] != retry[3]
                or [(entry["mood"], entry["energy"]) for entry in entries] != [(None, 4), (8, 7)]
                or entries[0]["id"] == entries[1]["id"]):
            raise RuntimeError("Запросы повтора, идентификаторы или оценки разошлись.")
        for path, body, _, entry in self.writes:
            if path != f'{DAY}/entries/{entry["id"]}' or json.loads(body) != {
                "mood": entry["mood"], "energy": entry["energy"],
            }:
                raise RuntimeError("Отметка сохранилась с другой датой или оценкой.")
        if self.reads.count((DAY, 200)) < 2 or (NEIGHBOR, 200) not in self.reads or self.sign_outs != [204]:
            raise RuntimeError("Не подтверждены повторное открытие дня, соседняя дата или выход.")

        request = self.demo.request_for(self.backend_port)
        token = sign_in(request, self.credential, expected_account="local-development")
        try:
            if request("GET", DAY, 200, token=token)["entries"] != entries or request(
                "GET", NEIGHBOR, 200, token=token,
            )["entries"] != []:
                raise RuntimeError("Сохранённые отметки не совпали с прочитанным днём.")
        finally:
            verify_session_revoked(request, token)
        if self.database_entries() != [dict(entry, date="2024-02-29") for entry in entries]:
            raise RuntimeError("Строки в PostgreSQL не совпали с подтверждёнными отметками.")

    def database_entries(self):
        query = """
            SELECT COALESCE(json_agg(json_build_object(
                'id', id, 'date', entry_date, 'mood', mood, 'energy', energy
            ) ORDER BY position), '[]'::json)
            FROM wellbeing_entries
        """
        result = subprocess.run([
            "psql", "-X", "-w", "-h", str(self.demo.socket_dir), "-p", str(POSTGRES_PORT),
            "-U", POSTGRES_USER, "-d", "postgres", "-At", "-v", "ON_ERROR_STOP=1", "-c", query,
        ], check=False, capture_output=True, text=True, timeout=8)
        if result.returncode:
            raise RuntimeError("Не удалось прочитать строки временной PostgreSQL.")
        return json.loads(result.stdout)
