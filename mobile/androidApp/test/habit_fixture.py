"""Exercise real habit history and writes while controlling selected emulator responses."""

from contextlib import closing, contextmanager
from dataclasses import dataclass, field
from datetime import date, timedelta
from http.client import HTTPConnection
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from threading import Event, Lock, Thread
from urllib.parse import parse_qs, urlencode, urlsplit
from uuid import UUID, uuid4

from demo import sign_in, verify_session_revoked


HABITS = "/v1/habits"
CONTROL = "/__habit_smoke/"
EXTRA = "40000000-0000-4000-8000-000000000000"
SIMPLE = "40000000-0000-4000-8000-000000000001"
COMPOUND = "40000000-0000-4000-8000-000000000002"
DATES = tuple((date(2024, 12, 30) + timedelta(days=index)).isoformat() for index in range(7))
WINDOW = {"from": DATES[0], "to": DATES[-1], "group_by": "day"}
TODAY = DATES[2]
PART_MARK_DATE = DATES[3]
PARTS = f"{HABITS}/{COMPOUND}/parts"
COMPOUND_HISTORY = f"{HABITS}/{COMPOUND}/history"
COMPLETIONS = f"{HABITS}/{SIMPLE}/completions/"
EXPECTED = {
    SIMPLE: ("Витамины", "simple", (0, 2, 0, 0, 1, 0, 0), None),
    COMPOUND: ("Зубы", "compound", (0, 0, 1, 0, 0, 2, 0), "2"),
}


@dataclass
class HeldHabitReply:
    habit: str
    waiting: Event = field(default_factory=Event)
    released: Event = field(default_factory=Event)
    completed: Event = field(default_factory=Event)


class HabitRelay:
    def __init__(self, backend_port, request, credential, *, mark=False, part_ids=None):
        self.backend_port = backend_port
        self.request = request
        self.credential = credential
        self.lock = Lock()
        self.hold = None
        self.released = []
        self.history_reads = []
        self.list_reads = []
        self.mark = mark
        self.part_ids = part_ids
        self.seeded_part_ids = None
        self.part_paths = tuple(f"{PARTS}/{part}/completions/{PART_MARK_DATE}" for part in part_ids or ())
        self.part_reads = []
        self.mark_writes = []
        self.mark_paths = []
        self.mark_replies_dropped = 0
        self.mark_retry_allowed = False
        self.mark_read_fails = False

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
            self.seeded_part_ids = morning, evening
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
        completion_put = self.mark and method == "PUT" and url.path.startswith(COMPLETIONS)
        part_put = method == "PUT" and url.path in self.part_paths
        if url.path.startswith(HABITS) and method != "GET" and not (completion_put or part_put):
            handler.respond(405)
            return
        payload, status, body, mime = forward_habit_request(self.backend_port, handler)

        hold = None
        drop = False
        with self.lock:
            if completion_put:
                self.mark_writes.append((url.path, payload, status))
                if status == 204:
                    if url.path not in self.mark_paths:
                        self.mark_paths.append(url.path)
                        if len(self.mark_paths) == 1:
                            self.mark_read_fails = True
                        if len(self.mark_paths) == 3:
                            self.hold = HeldHabitReply(SIMPLE)
                    if len(self.mark_paths) >= 2 and url.path == self.mark_paths[1] and not self.mark_retry_allowed:
                        drop = True
                        self.mark_replies_dropped += 1
            if part_put:
                self.mark_writes.append((url.path, payload, status))
                drop = self.prepare_part_reply(url.path, status)
            if self.part_ids and method == "GET" and url.path == PARTS:
                if self.mark_read_fails and status == 200:
                    self.mark_read_fails = False
                    status, body, mime = 500, b'{"code":"storage_error"}', "application/json"
                self.part_reads.append((url.path, parse_qs(url.query), status))
            if url.path == HABITS and status == 200:
                self.list_reads.append((parse_qs(url.query), len(json.loads(body)["habits"])))
            if url.path.startswith(f"{HABITS}/") and url.path.endswith("/history"):
                habit = url.path.split("/")[-2]
                if self.mark_read_fails and habit == SIMPLE and status == 200:
                    self.mark_read_fails = False
                    status, body, mime = 500, b'{"code":"storage_error"}', "application/json"
                self.history_reads.append((habit, parse_qs(url.query), status))
                if self.part_ids and url.path == COMPOUND_HISTORY:
                    self.part_reads.append((url.path, parse_qs(url.query), status))
                if self.hold and self.hold.habit == habit and not self.hold.waiting.is_set() and status == 200:
                    hold = self.hold
                    hold.waiting.set()
        if drop:
            # Keep even automatic transport retries under the outage until the UI retries.
            handler.close_connection = True
            return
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

    def prepare_part_reply(self, path, status):
        if status != 204:
            return False
        morning, evening = self.part_paths
        if path == evening:
            self.hold = HeldHabitReply(COMPOUND)
        elif path == morning and not self.mark_retry_allowed:
            self.mark_replies_dropped += 1
            return True
        else:
            self.mark_read_fails = True
        return False

    def control(self, handler, action):
        if handler.command == "POST" and action == "seed":
            self.seed()
            handler.respond(204)
            return
        with self.lock:
            hold = self.hold
            if self.part_ids and handler.command == "GET" and action == "parts":
                ids = dict(zip(("morning", "evening"), self.part_ids, strict=True))
                handler.respond(200, json.dumps(ids).encode(), "application/json")
                return
            if (self.mark or self.part_ids) and handler.command == "POST" and action == "allow_retry":
                if self.mark_replies_dropped and not self.mark_retry_allowed:
                    self.mark_retry_allowed = True
                    handler.respond(204)
                    return
            if handler.command == "GET" and action == "status":
                status = {"waiting": bool(hold and hold.waiting.is_set() and not hold.completed.is_set()),
                          "completed": bool(hold and hold.completed.is_set())}
                handler.respond(200, json.dumps(status).encode(), "application/json")
                return
            if handler.command == "POST" and action.startswith("hold/"):
                habit = action.removeprefix("hold/")
                if habit in EXPECTED and (hold is None or hold.completed.is_set()):
                    self.hold = HeldHabitReply(habit)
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
        self.verify_saved_history()

    def verify_marks(self):
        dropped = self.mark_replies_dropped
        if not dropped or not self.mark_retry_allowed or len(self.mark_paths) != 3:
            raise RuntimeError("Ожидались три отдельные отметки и потерянный ответ перед ручным повтором.")
        first, replay, last = self.mark_paths
        expected_paths = [first] + [replay] * (dropped + 1) + [last]
        if [path for path, _, _ in self.mark_writes] != expected_paths:
            raise RuntimeError("Эмулятор повторил не ту отметку или отправил лишнюю команду записи.")
        for path, body, status in self.mark_writes:
            completion_id = path.removeprefix(COMPLETIONS)
            if (path != COMPLETIONS + str(UUID(completion_id)) or status != 204
                    or json.loads(body or b"{}") != {"date": TODAY}):
                raise RuntimeError("Записана неожиданная привычка, дата или команда отметки.")
        if any(write != self.mark_writes[1] for write in self.mark_writes[2:-1]):
            raise RuntimeError("При повторе отметки изменилось тело запроса.")

        query = {key: [value] for key, value in WINDOW.items()}
        expected = [(COMPOUND, 200), (SIMPLE, 200), (SIMPLE, 500), (SIMPLE, 200), (SIMPLE, 200), (SIMPLE, 200)]
        if self.history_reads != [(habit, query, status) for habit, status in expected] or self.released != [SIMPLE]:
            raise RuntimeError("Не подтверждены адресное восстановление чтения или выход до последнего ответа.")
        self.verify_saved_history(today_marks=3)

    def verify_part_marks(self):
        dropped = self.mark_replies_dropped
        if not dropped or not self.mark_retry_allowed:
            raise RuntimeError("Ожидался потерянный ответ перед ручным повтором части.")
        morning, evening = self.part_paths
        expected_writes = [(morning, None, 204)] * (dropped + 1) + [(evening, None, 204)]
        if self.mark_writes != expected_writes:
            raise RuntimeError("Изменились адрес, дата, тело повтора или число запросов записи.")
        week_query = {key: [value] for key, value in WINDOW.items()}
        part_query = {"date": [PART_MARK_DATE]}
        week_read = (COMPOUND_HISTORY, week_query, 200)
        part_read = (PARTS, part_query, 200)
        expected_reads = [
            week_read, part_read, (PARTS, part_query, 500), part_read, week_read,
            part_read, week_read, week_read, part_read,
        ]
        if self.part_reads != expected_reads or self.released != [COMPOUND]:
            raise RuntimeError("Не подтверждены повтор чтения или обновление недели после закрытия частей.")
        self.verify_saved_history(today_marks=3, compound_part_marked=True)

        token = sign_in(self.request, self.credential, expected_account="local-development")
        try:
            for day, expected in ((PART_MARK_DATE, (True, True)), (TODAY, (True, False))):
                snapshot = self.request("GET", f"{PARTS}?date={day}", 200, token=token)
                actual = (snapshot["date"], snapshot["goal"], snapshot["completed_count"])
                if actual != (day, 2, sum(expected)):
                    raise RuntimeError("Не совпали дата, цель или счётчик частей.")
                parts = [(part["id"], part["name"], part["completed"]) for part in snapshot["parts"]]
                if parts != list(zip(self.part_ids, ("Утро", "Вечер"), expected, strict=True)):
                    raise RuntimeError("Ожидались две части в исходном порядке и неизменённый соседний день.")
        finally:
            verify_session_revoked(self.request, token)

    def verify_saved_history(self, *, today_marks=None, compound_part_marked=False):
        token = sign_in(self.request, self.credential, expected_account="local-development")
        try:
            for habit, (_, _, counts, goal) in EXPECTED.items():
                response = self.request("GET", f"{HABITS}/{habit}/history?{urlencode(WINDOW)}", 200, token=token)
                periods = response["periods"]
                if response["group_by"] != "day" or len(periods) != len(DATES):
                    raise RuntimeError("На стенде ожидалось семь дневных результатов.")
                for period, day, count in zip(periods, DATES, counts, strict=True):
                    if today_marks is not None and habit == SIMPLE and day == TODAY:
                        count = today_marks
                    if compound_part_marked and habit == COMPOUND and day == PART_MARK_DATE:
                        count = 2
                    actual = (period["period_start"], period["first_day"], period["last_day"],
                              period["completed_count"], period["goal_total"])
                    if actual != (day, day, day, count, goal):
                        raise RuntimeError("Даты, отметки или цель привычки разошлись с данными стенда.")
        finally:
            verify_session_revoked(self.request, token)


def forward_habit_request(backend_port, handler):
    size = int(handler.headers.get("Content-Length", "0"))
    payload = handler.rfile.read(size) if size else None
    headers = {name: handler.headers[name] for name in ("Authorization", "Content-Type") if name in handler.headers}
    with closing(HTTPConnection("127.0.0.1", backend_port, timeout=8)) as backend:
        backend.request(handler.command, handler.path, payload, headers)
        with backend.getresponse() as response:
            return payload, response.status, response.read(), response.getheader("Content-Type")


@contextmanager
def habit_relay(backend_port, request, credential, *, mark=False, part_ids=None):
    relay = HabitRelay(backend_port, request, credential, mark=mark, part_ids=part_ids)
    with serve_habit_relay(relay) as relay_port:
        yield relay_port, relay


@contextmanager
def serve_habit_relay(relay):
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
            yield server.server_port
        finally:
            if relay.hold:
                relay.hold.released.set()
            server.shutdown()
            worker.join()
