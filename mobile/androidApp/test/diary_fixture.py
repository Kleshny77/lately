"""Seed an isolated demo API and exercise delayed and incomplete diary responses."""

from contextlib import contextmanager
from http.client import HTTPConnection
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from threading import Event, Lock, Thread
from urllib.parse import parse_qs, urlsplit

from demo import sign_in, verify_session_revoked


DIARY_DAYS = "/v1/diary/days"
TITLE_DAY = f"{DIARY_DAYS}/2024-03-04"
TITLE_WRITES = ("Museum day", "River evening", "Private draft")
ENTRY_TRANSCRIPTS = ("Android saved note", "Android retry note", "Android note before logout")
CLARIFICATION_ENTRY = "30000000-0000-4000-8000-000000000005"
CLARIFICATION_TEXTS = (
    "Android clarification after reread", "Android clarification after lost reply",
    "Android clarification before back", "Android clarification before logout",
)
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
        title = request("PUT", f"{TITLE_DAY}/title", 200, {"title": "День в музее"}, token)
        if title != {"title": "День в музее"}:
            raise RuntimeError("Демостенд не сохранил заголовок.")
    finally:
        verify_session_revoked(request, token)


class DiaryRelay:
    def __init__(self, backend_port, *, scenario):
        self.backend_port = backend_port
        self.scenario = scenario
        self.waiting = Event()
        self.release = Event()
        self.completed = Event()
        self.released_by_test = Event()
        self.lock = Lock()
        self.older_pages = 0
        self.title_writes = []
        self.titles_read = []
        self.title_reply_truncated = Event()
        self.entry_writes = []
        self.entry_reply_truncated = Event()
        self.clarification_writes = []
        self.clarification_reads = []
        self.clarification_read_fails = False
        self.clarification_replies_dropped = 0
        self.clarification_retry_allowed = Event()
        self.clarification_replies_released = 0

    def handle(self, handler):
        url = urlsplit(handler.path)
        if handler.command == "GET" and url.path == "/__diary_smoke/status":
            body = json.dumps({
                "waiting": self.waiting.is_set() and not self.completed.is_set(),
                "completed": self.completed.is_set(),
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
        if self.scenario == "clarification" and handler.command == "POST" and url.path == "/__diary_smoke/allow_retry":
            if self.clarification_replies_dropped == 0 or self.clarification_retry_allowed.is_set():
                handler.respond(409)
            else:
                self.clarification_retry_allowed.set()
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
        truncate = False
        drop = False
        if self.scenario == "title":
            if handler.command == "PUT" and url.path.startswith(DIARY_DAYS + "/") and url.path.endswith("/title"):
                requested = json.loads(payload or b"{}").get("title")
                accepted = json.loads(body).get("title") if code == 200 else None
                with self.lock:
                    self.title_writes.append((url.path, requested, code, accepted))
                truncate = accepted == TITLE_WRITES[1]
                hold = accepted == TITLE_WRITES[2]
            if code == 200 and handler.command == "GET" and url.path == TITLE_DAY:
                with self.lock:
                    self.titles_read.append(json.loads(body).get("title"))
        elif self.scenario == "entry":
            if handler.command == "PUT" and url.path.startswith(DIARY_DAYS + "/") and "/entries/" in url.path:
                accepted = json.loads(body) if code in (200, 201) else None
                with self.lock:
                    self.entry_writes.append((url.path, payload, code, accepted))
                if code == 201:
                    truncate = accepted.get("transcript") == ENTRY_TRANSCRIPTS[1]
                    hold = accepted.get("transcript") == ENTRY_TRANSCRIPTS[2]
        elif self.scenario == "clarification":
            with self.lock:
                if handler.command == "PUT" and url.path.startswith(f"{TITLE_DAY}/entries/"):
                    event = json.loads(payload or b"{}").get("event")
                    self.clarification_writes.append((url.path, payload, code, event))
                    # Keep automatic transport retries under the same simulated outage.
                    if code in (201, 204) and event == CLARIFICATION_TEXTS[1]:
                        drop = not self.clarification_retry_allowed.is_set()
                        if drop:
                            self.clarification_replies_dropped += 1
                    if code == 201:
                        if event == CLARIFICATION_TEXTS[0]:
                            self.clarification_read_fails = True
                        hold = event in CLARIFICATION_TEXTS[2:]
                if handler.command == "GET" and url.path == TITLE_DAY:
                    if self.clarification_read_fails:
                        self.clarification_read_fails = False
                        code, body, content_type = 500, b'{"code":"storage_error"}', "application/json"
                    self.clarification_reads.append((parse_qs(url.query), code))
        elif code == 200 and handler.command == "GET" and url.path == DIARY_DAYS and "before" in parse_qs(url.query):
            with self.lock:
                self.older_pages += 1
                hold = self.older_pages == 2
        if drop:
            # An empty successful response is recognized from its status alone.
            handler.close_connection = True
            return
        if hold:
            self.waiting.clear()
            self.release.clear()
            self.completed.clear()
            self.released_by_test.clear()
            self.waiting.set()
            self.release.wait(timeout=20)
        try:
            handler.respond(code, body, content_type, truncate=truncate)
            if truncate:
                if self.scenario == "entry":
                    self.entry_reply_truncated.set()
                else:
                    self.title_reply_truncated.set()
        except (BrokenPipeError, ConnectionResetError):
            # Logout is allowed to cancel the client socket before it receives the reply.
            pass
        finally:
            if hold:
                if self.scenario == "clarification" and self.released_by_test.is_set():
                    self.clarification_replies_released += 1
                self.completed.set()


@contextmanager
def diary_relay(backend_port, *, scenario="read"):
    relay = DiaryRelay(backend_port, scenario=scenario)
    with serve_demo_relay(relay.handle, relay.release.set) as port:
        yield port, relay


@contextmanager
def serve_demo_relay(handle, release):
    class Handler(BaseHTTPRequestHandler):
        def respond(self, code, data=b"", content_type=None, *, truncate=False):
            self.send_response(code)
            self.send_header("Content-Length", str(len(data)))
            if content_type:
                self.send_header("Content-Type", content_type)
            self.end_headers()
            if data:
                # Leave the advertised length intact after forwarding the successful status.
                self.wfile.write(data[:1] if truncate else data)
            if truncate:
                self.close_connection = True

        def handle_request(self):
            handle(self)

        do_GET = do_POST = do_PUT = do_DELETE = handle_request

        def log_message(self, *_):
            pass

    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
        worker = Thread(target=server.serve_forever, daemon=True)
        worker.start()
        try:
            yield server.server_port
        finally:
            release()
            server.shutdown()
            worker.join()
