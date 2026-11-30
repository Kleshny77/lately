"""Seed an isolated demo API and hold an older-page response during sign-out."""

from contextlib import contextmanager
from http.client import HTTPConnection
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from threading import Event, Lock, Thread
from urllib.parse import parse_qs, urlsplit

from demo import sign_in, verify_session_revoked


DIARY_DAYS = "/v1/diary/days"
FIXTURE_RECORDS = (
    ("2024-03-04", "Вымышленная запись о музее", ["Поездка в музей", "Поездка в музей"]),
    ("2024-03-04", "Вторая запись о прогулке", ["Прогулка у реки"]),
    ("2024-03-02", "Черновик без заголовка", []),
    ("2024-02-29", "Вечерняя запись", ["Ужин с друзьями"]),
    ("2024-03-04", "Вечерняя запись о встрече", ["Встретился с командой"]),
)


def seed_diary(request, credential):
    token = sign_in(request, credential, expected_account="local-development")
    try:
        snapshot = request("GET", DIARY_DAYS, 200, token=token)
        if snapshot.get("days") != []:
            raise RuntimeError("Для проверки нужен пустой демодневник.")
        for number, (day, transcript, events) in enumerate(FIXTURE_RECORDS, start=1):
            entry_id = f"30000000-0000-4000-8000-{number:012d}"
            request("PUT", f"{DIARY_DAYS}/{day}/entries/{entry_id}", 201,
                    {"transcript": transcript, "events": events}, token)
        title = request("PUT", f"{DIARY_DAYS}/2024-03-04/title", 200, {"title": "День в музее"}, token)
        if title != {"title": "День в музее"}:
            raise RuntimeError("Демостенд не сохранил заголовок.")
    finally:
        verify_session_revoked(request, token)


class DiaryRelay:
    def __init__(self, backend_port):
        self.backend_port = backend_port
        self.waiting = Event()
        self.release = Event()
        self.completed = Event()
        self.released_by_test = Event()
        self.lock = Lock()
        self.older_pages = 0

    def handle(self, handler):
        url = urlsplit(handler.path)
        if handler.command == "GET" and url.path == "/__diary_smoke/status":
            body = json.dumps({
                "waiting": self.waiting.is_set(), "completed": self.completed.is_set(),
            }).encode()
            handler.respond(200, body, "application/json")
            return
        if handler.command == "POST" and url.path == "/__diary_smoke/release":
            if not self.waiting.is_set() or self.completed.is_set():
                handler.respond(409)
                return
            self.released_by_test.set()
            self.release.set()
            handler.respond(204)
            return

        size = int(handler.headers.get("Content-Length", "0"))
        payload = handler.rfile.read(size) if size else None
        headers = {name: handler.headers[name] for name in ("Authorization", "Content-Type")
                   if name in handler.headers}
        connection = HTTPConnection("127.0.0.1", self.backend_port, timeout=8)
        try:
            connection.request(handler.command, handler.path, payload, headers)
            with connection.getresponse() as response:
                code, body, content_type = response.status, response.read(), response.getheader("Content-Type")
        finally:
            connection.close()

        hold = False
        if code == 200 and handler.command == "GET" and url.path == DIARY_DAYS and "before" in parse_qs(url.query):
            with self.lock:
                self.older_pages += 1
                hold = self.older_pages == 2
        if hold:
            self.waiting.set()
            self.release.wait(timeout=20)
        try:
            handler.respond(code, body, content_type)
        except (BrokenPipeError, ConnectionResetError):
            # Logout is allowed to cancel the client socket before it receives the reply.
            pass
        finally:
            if hold:
                self.completed.set()


@contextmanager
def diary_relay(backend_port):
    relay = DiaryRelay(backend_port)

    class Handler(BaseHTTPRequestHandler):
        def respond(self, code, data=b"", content_type=None):
            self.send_response(code)
            self.send_header("Content-Length", str(len(data)))
            if content_type:
                self.send_header("Content-Type", content_type)
            self.end_headers()
            if data:
                self.wfile.write(data)

        def handle_request(self):
            relay.handle(self)

        do_GET = do_POST = do_DELETE = handle_request

        def log_message(self, *_):
            pass

    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
        worker = Thread(target=server.serve_forever, daemon=True)
        worker.start()
        try:
            yield server.server_port, relay
        finally:
            relay.release.set()
            server.shutdown()
            worker.join()
