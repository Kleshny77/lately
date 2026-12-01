"""Seed and read real habit history while holding selected emulator responses."""

from contextlib import closing, contextmanager
from dataclasses import dataclass, field
from datetime import date, timedelta
from http.client import HTTPConnection
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from threading import Event, Lock, Thread
from urllib.parse import parse_qs, urlencode, urlsplit
from uuid import uuid4

from demo import sign_in, verify_session_revoked


HABITS = "/v1/habits"
CONTROL = "/__habit_smoke/"
EXTRA = "40000000-0000-4000-8000-000000000000"
SIMPLE = "40000000-0000-4000-8000-000000000001"
COMPOUND = "40000000-0000-4000-8000-000000000002"
DATES = tuple((date(2024, 12, 30) + timedelta(days=index)).isoformat() for index in range(7))
WINDOW = {"from": DATES[0], "to": DATES[-1], "group_by": "day"}
EXPECTED = {
    SIMPLE: ("Витамины", "simple", (0, 2, 0, 0, 1, 0, 0), None),
    COMPOUND: ("Зубы", "compound", (0, 0, 1, 0, 0, 2, 0), "2"),
}


@dataclass
class HeldHistory:
    habit: str
    waiting: Event = field(default_factory=Event)
    released: Event = field(default_factory=Event)
    completed: Event = field(default_factory=Event)


class HabitRelay:
    def __init__(self, backend_port, request, credential):
        self.backend_port = backend_port
        self.request = request
        self.credential = credential
        self.lock = Lock()
        self.hold = None
        self.released = []
        self.history_reads = []
        self.list_reads = []

    def seed(self):
        token = sign_in(self.request, self.credential, expected_account="local-development")
        try:
            if self.request("GET", HABITS, 200, token=token) != {"habits": [], "next_after": None}:
                raise RuntimeError("Для прогона нужен пустой список вымышленных привычек.")
            self.request("PUT", f"{HABITS}/{EXTRA}", 201, {"name": "Крем для рук"}, token)
            self.request("PUT", f"{HABITS}/{SIMPLE}", 201, {"name": EXPECTED[SIMPLE][0]}, token)
            compound = self.request("PUT", f"{HABITS}/{COMPOUND}/compound", 201, {
                "name": EXPECTED[COMPOUND][0], "start_date": DATES[0], "parts": ["Утро", "Вечер"],
            }, token)
            for day in (DATES[1], DATES[1], DATES[4]):
                self.request("PUT", f"{HABITS}/{SIMPLE}/completions/{uuid4()}", 204, {"date": day}, token)
            morning, evening = (part["id"] for part in compound["parts"])
            for part, day in ((morning, DATES[2]), (morning, DATES[5]), (evening, DATES[5])):
                self.request("PUT", f"{HABITS}/{COMPOUND}/parts/{part}/completions/{day}", 204, token=token)
        finally:
            verify_session_revoked(self.request, token)

    def handle(self, handler):
        url = urlsplit(handler.path)
        method = handler.command
        if url.path.startswith(CONTROL):
            self.control(handler, url.path.removeprefix(CONTROL))
            return
        if url.path.startswith(HABITS) and method != "GET":
            handler.respond(405)
            return
        size = int(handler.headers.get("Content-Length", "0"))
        payload = handler.rfile.read(size) if size else None
        headers = {name: handler.headers[name] for name in ("Authorization", "Content-Type") if name in handler.headers}
        with closing(HTTPConnection("127.0.0.1", self.backend_port, timeout=8)) as backend:
            backend.request(method, handler.path, payload, headers)
            with backend.getresponse() as response:
                status, body, mime = response.status, response.read(), response.getheader("Content-Type")

        hold = None
        with self.lock:
            if url.path == HABITS and status == 200:
                self.list_reads.append((parse_qs(url.query), len(json.loads(body)["habits"])))
            if url.path.startswith(f"{HABITS}/") and url.path.endswith("/history"):
                habit = url.path.split("/")[-2]
                self.history_reads.append((habit, parse_qs(url.query), status))
                if self.hold and self.hold.habit == habit and not self.hold.waiting.is_set() and status == 200:
                    hold = self.hold
                    hold.waiting.set()
        if hold:
            hold.released.wait(timeout=25)
        try:
            handler.respond(status, body, mime)
        except (BrokenPipeError, ConnectionResetError):
            pass
        finally:
            if hold:
                with self.lock:
                    if hold.released.is_set():
                        self.released.append(hold.habit)
                    hold.completed.set()

    def control(self, handler, action):
        if handler.command == "POST" and action == "seed":
            self.seed()
            handler.respond(204)
            return
        with self.lock:
            hold = self.hold
            if handler.command == "GET" and action == "status":
                status = {"waiting": bool(hold and hold.waiting.is_set() and not hold.completed.is_set()),
                          "completed": bool(hold and hold.completed.is_set())}
                handler.respond(200, json.dumps(status).encode(), "application/json")
                return
            if handler.command == "POST" and action.startswith("hold/"):
                habit = action.removeprefix("hold/")
                if habit in EXPECTED and (hold is None or hold.completed.is_set()):
                    self.hold = HeldHistory(habit)
                    handler.respond(204)
                    return
            if (handler.command == "POST" and action == "release" and hold and hold.waiting.is_set()
                    and not hold.completed.is_set() and not hold.released.is_set()):
                hold.released.set()
                handler.respond(204)
                return
        handler.respond(409)

    def verify(self):
        expected_list = [({"limit": ["2"]}, 0), ({"limit": ["2"]}, 2),
                         ({"limit": ["2"], "after": [SIMPLE]}, 1)]
        if self.list_reads != expected_list:
            raise RuntimeError("Ожидался пустой список, затем две страницы привычек по курсору.")
        query = {key: [value] for key, value in WINDOW.items()}
        if self.history_reads != [(habit, query, 200) for habit in (SIMPLE, SIMPLE, COMPOUND, COMPOUND)]:
            raise RuntimeError("Эмулятор запросил неожиданную привычку или диапазон недели.")
        if self.released != [SIMPLE, COMPOUND]:
            raise RuntimeError("Эмулятор не освободил оба задержанных ответа.")

        token = sign_in(self.request, self.credential, expected_account="local-development")
        try:
            for habit, (_, _, counts, goal) in EXPECTED.items():
                response = self.request("GET", f"{HABITS}/{habit}/history?{urlencode(WINDOW)}", 200, token=token)
                periods = response["periods"]
                if response["group_by"] != "day" or len(periods) != len(DATES):
                    raise RuntimeError("На стенде ожидалось семь дневных результатов.")
                for period, day, count in zip(periods, DATES, counts, strict=True):
                    actual = (period["period_start"], period["first_day"], period["last_day"],
                              period["completed_count"], period["goal_total"])
                    if actual != (day, day, day, count, goal):
                        raise RuntimeError("Даты, отметки или цель привычки разошлись с данными стенда.")
        finally:
            verify_session_revoked(self.request, token)


@contextmanager
def habit_relay(backend_port, request, credential):
    relay = HabitRelay(backend_port, request, credential)

    class Handler(BaseHTTPRequestHandler):
        def respond(self, status, body=b"", mime=None):
            self.send_response(status)
            self.send_header("Content-Length", str(len(body)))
            if mime:
                self.send_header("Content-Type", mime)
            self.end_headers()
            if body:
                self.wfile.write(body)

        def handle_request(self):
            relay.handle(self)

        do_GET = do_POST = do_PUT = do_DELETE = handle_request

        def log_message(self, *_):
            pass

    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
        worker = Thread(target=server.serve_forever, daemon=True)
        worker.start()
        try:
            yield server.server_port, relay
        finally:
            if relay.hold:
                relay.hold.released.set()
            server.shutdown()
            worker.join()
