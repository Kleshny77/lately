"""Check calendar boundaries against the real temporary habit store."""

from calendar import monthrange
from datetime import date, timedelta
import json
from threading import Lock
from urllib.parse import parse_qs, urlencode, urlsplit

from demo import sign_in, verify_session_revoked
from habit_fixture import COMPOUND, CONTROL, HABITS, HeldHabitReply, forward_habit_request


HISTORY = f"{HABITS}/{COMPOUND}/history"
MONTH = ("week", "2025-01-01", "2025-01-31")
CURRENT = ("day", "2024-12-30", "2025-01-05")
LAST = ("day", "2025-01-27", "2025-02-02")
MONTH_MARKS = {
    "2024-12-31": (0, 1),
    "2025-01-01": (0,),
    "2025-01-05": (0, 1),
    "2025-01-15": (1,),
    "2025-01-31": (0, 1),
    "2025-02-01": (0,),
}
MONTH_ROWS = [
    ("2024-12-30", "2025-01-01", "2025-01-05", 3, "10", 5, 1),
    ("2025-01-06", "2025-01-06", "2025-01-12", 0, "14", 7, 0),
    ("2025-01-13", "2025-01-13", "2025-01-19", 1, "14", 7, 0),
    ("2025-01-20", "2025-01-20", "2025-01-26", 0, "14", 7, 0),
    ("2025-01-27", "2025-01-27", "2025-01-31", 2, "10", 5, 1),
]
YEAR = ("month", "2025-01-01", "2025-12-31")
FEBRUARY = ("week", "2025-02-01", "2025-02-28")
FEBRUARY_EDGE = ("day", "2025-02-24", "2025-03-02")
YEAR_MARKS = {
    "2024-12-31": (0, 1),
    "2025-01-01": (0,),
    "2025-01-05": (0, 1),
    "2025-02-01": (0,),
    "2025-02-03": (0, 1),
    "2025-02-28": (0, 1),
    "2025-03-01": (1,),
    "2025-12-31": (0, 1),
    "2026-01-01": (1,),
}
FEBRUARY_ROWS = [
    ("2025-01-27", "2025-02-01", "2025-02-02", 1, "4", 2, 0),
    ("2025-02-03", "2025-02-03", "2025-02-09", 2, "14", 7, 1),
    ("2025-02-10", "2025-02-10", "2025-02-16", 0, "14", 7, 0),
    ("2025-02-17", "2025-02-17", "2025-02-23", 0, "14", 7, 0),
    ("2025-02-24", "2025-02-24", "2025-02-28", 2, "10", 5, 1),
]
QUERY_KEYS = ("group_by", "from", "to")
PERIOD_KEYS = ("period_start", "first_day", "last_day", "completed_count", "goal_total",
               "days_with_goal", "days_meeting_goal")


def day_rows(window, marks):
    first, last = map(date.fromisoformat, window[1:])
    dates = [(first + timedelta(days=index)).isoformat() for index in range((last - first).days + 1)]
    counts = [len(marks.get(day, ())) for day in dates]
    return [(day, day, day, count, "2", 1, int(count == 2)) for day, count in zip(dates, counts)]


def year_rows():
    for month in range(1, 13):
        days = monthrange(2025, month)[1]
        first, last = f"2025-{month:02d}-01", f"2025-{month:02d}-{days}"
        daily = day_rows(("day", first, last), YEAR_MARKS)
        yield first, first, last, sum(row[3] for row in daily), str(2 * days), days, sum(row[6] for row in daily)


class HabitCalendarRelay:
    def __init__(self, backend_port, request, credential, *, marks, window, hold_action):
        self.backend_port = backend_port
        self.request = request
        self.credential = credential
        self.marks = marks
        self.window = window
        self.hold_action = hold_action
        self.lock = Lock()
        self.hold = None
        self.fail_first_read = True
        self.reads = []
        self.writes = []
        self.sign_outs = []

    def seed(self):
        token = sign_in(self.request, self.credential, expected_account="local-development")
        try:
            if self.request("GET", HABITS, 200, token=token) != {"habits": [], "next_after": None}:
                raise RuntimeError("Для прогона календаря нужен пустой список вымышленных привычек.")
            habit = self.request("PUT", f"{HABITS}/{COMPOUND}/compound", 201, {
                "name": "Зубы", "start_date": "2024-12-30", "parts": ["Утро", "Вечер"],
            }, token)
            parts = [part["id"] for part in habit["parts"]]
            for day, indices in self.marks.items():
                for index in indices:
                    path = f"{HABITS}/{COMPOUND}/parts/{parts[index]}/completions/{day}"
                    self.request("PUT", path, 204, token=token)
        finally:
            verify_session_revoked(self.request, token)

    def handle(self, handler):
        url = urlsplit(handler.path)
        method = handler.command
        if url.path.startswith(CONTROL):
            self.control(handler, url.path.removeprefix(CONTROL))
            return
        if url.path.startswith(f"{HABITS}/") and method != "GET":
            with self.lock:
                self.writes.append(method)
            handler.respond(405)
            return
        _, status, body, mime = forward_habit_request(self.backend_port, handler)
        held = None
        with self.lock:
            if method == "DELETE" and url.path == "/v1/auth/session":
                self.sign_outs.append(status)
            if url.path == HISTORY:
                params = parse_qs(url.query)
                window = tuple(params.get(key, [""])[0] for key in QUERY_KEYS)
                if window == self.window and status == 200:
                    if self.fail_first_read:
                        self.fail_first_read = False
                        status, body, mime = 500, b'{"code":"storage_error"}', "application/json"
                    elif self.hold and not self.hold.waiting.is_set():
                        held = self.hold
                        held.waiting.set()
                self.reads.append((window, status))
        if held:
            held.released.wait(timeout=25)
        try:
            handler.respond(status, body, mime)
        except (BrokenPipeError, ConnectionResetError):
            pass
        finally:
            if held:
                held.completed.set()

    def control(self, handler, action):
        with self.lock:
            held = self.hold
            if handler.command == "POST" and action == self.hold_action and held is None:
                self.hold = HeldHabitReply(COMPOUND)
                handler.respond(204)
                return
            if handler.command == "POST" and action == "release" and held and held.waiting.is_set():
                if not held.released.is_set() and not held.completed.is_set():
                    held.released.set()
                    handler.respond(204)
                    return
            if handler.command == "GET" and action == "status":
                waiting = bool(held and held.waiting.is_set() and not held.completed.is_set())
                completed = bool(held and held.completed.is_set())
                body = json.dumps({"waiting": waiting, "completed": completed}).encode()
                handler.respond(200, body, "application/json")
                return
        handler.respond(409)

    def verify_reads(self, prefix, expected_windows, min_current_reads):
        if self.reads[:len(prefix)] != prefix:
            raise RuntimeError("После ошибки клиент должен повторить чтение того же периода.")
        successes = [window for window, status in self.reads if status == 200]
        if set(successes) != expected_windows or successes.count(CURRENT) < min_current_reads:
            raise RuntimeError("Клиент запросил неожиданный период или не вернулся к текущей неделе.")
        held = self.hold
        if not held or not held.released.is_set() or not held.completed.is_set() or self.writes or self.sign_outs != [204]:
            raise RuntimeError("Ожидались запоздалый ответ, выход и отсутствие записей привычек.")

    def verify_persisted(self, expected_periods):
        token = sign_in(self.request, self.credential, expected_account="local-development")
        try:
            for window, expected in expected_periods:
                query = urlencode(dict(zip(QUERY_KEYS, window)))
                loaded = self.request("GET", f"{HISTORY}?{query}", 200, token=token)
                periods = [tuple(period[key] for key in PERIOD_KEYS) for period in loaded["periods"]]
                if loaded["group_by"] != window[0] or periods != expected:
                    raise RuntimeError("Границы периодов, отметки или цели разошлись с данными стенда.")
        finally:
            verify_session_revoked(self.request, token)


class HabitMonthRelay(HabitCalendarRelay):
    def __init__(self, backend_port, request, credential):
        super().__init__(backend_port, request, credential, marks=MONTH_MARKS, window=MONTH, hold_action="hold/month")

    def verify(self):
        self.verify_reads([(CURRENT, 200), (MONTH, 500), (MONTH, 200)], {CURRENT, LAST, MONTH}, min_current_reads=3)
        self.verify_persisted(((MONTH, MONTH_ROWS), (CURRENT, day_rows(CURRENT, MONTH_MARKS)),
                               (LAST, day_rows(LAST, MONTH_MARKS))))


class HabitYearRelay(HabitCalendarRelay):
    def __init__(self, backend_port, request, credential):
        super().__init__(backend_port, request, credential, marks=YEAR_MARKS, window=YEAR, hold_action="hold/year")

    def verify(self):
        self.verify_reads([(CURRENT, 200), (MONTH, 200), (YEAR, 500), (YEAR, 200)],
                          {CURRENT, MONTH, YEAR, FEBRUARY, FEBRUARY_EDGE}, min_current_reads=2)
        self.verify_persisted(((YEAR, list(year_rows())), (FEBRUARY, FEBRUARY_ROWS),
                               (FEBRUARY_EDGE, day_rows(FEBRUARY_EDGE, YEAR_MARKS))))
