"""Check Android habit goal writes and readback against a fresh PostgreSQL demo."""

import json
from urllib.parse import urlencode, urlsplit

from demo import sign_in, verify_session_revoked
from habit_fixture import (
    COMPOUND, DATES, EXPECTED, HABITS, SIMPLE, WINDOW,
    HabitRelay, HeldHabitReply, forward_habit_request,
)


GOAL_PATH = f"{HABITS}/{SIMPLE}/goals/"
CLEAR_DATE = "2025-01-06"
AFTER_CLEAR = "2025-01-07"
WRITES = [(DATES[2], 2), (DATES[3], 3), (CLEAR_DATE, None), (AFTER_CLEAR, 4)]


class HabitGoalRelay(HabitRelay):
    def __init__(self, backend_port, request, credential):
        super().__init__(backend_port, request, credential)
        self.goal_requests = []
        self.goal_writes = []
        self.dropped = False

    def handle(self, handler):
        path = urlsplit(handler.path).path
        if handler.command != "PUT" or not path.startswith(GOAL_PATH):
            return super().handle(handler)
        day = path.removeprefix(GOAL_PATH)
        framed = "Content-Length" in handler.headers
        chunked = handler.headers.get("Transfer-Encoding", "").lower() == "chunked"
        self.goal_requests.append((day, framed, chunked))
        payload, status, body, mime = forward_habit_request(self.backend_port, handler)
        self.goal_writes.append((day, json.loads(payload or b"{}"), status))
        if day == CLEAR_DATE and status == 204:
            self.dropped = True
            handler.close_connection = True
            return
        if day != AFTER_CLEAR or status != 204:
            handler.respond(status, body, mime)
            return

        hold = HeldHabitReply(SIMPLE)
        with self.lock:
            hold.waiting.set()
            self.hold = hold
        hold.released.wait(timeout=25)
        try:
            handler.respond(status, body, mime)
        except (BrokenPipeError, ConnectionResetError):
            pass
        finally:
            hold.completed.set()

    def verify(self):
        writes = [(day, {"times_per_day": count}, 204) for day, count in WRITES]
        if self.goal_writes != writes or not self.dropped:
            raise RuntimeError("Ожидались две цели, снятие цели без повтора и отдельная запись перед выходом.")
        week = {key: [value] for key, value in WINDOW.items()}
        clear_day = {"from": [CLEAR_DATE], "to": [CLEAR_DATE], "group_by": ["day"]}
        reads = [(COMPOUND, week, 200)] + [(SIMPLE, week, 200)] * 4 + [(SIMPLE, clear_day, 200)]
        if self.history_reads != reads or not self.hold or not self.hold.completed.is_set():
            raise RuntimeError("Не подтверждены обновление недели, проверка выбранной даты или выход.")

        token = sign_in(self.request, self.credential, expected_account="local-development")
        try:
            query = urlencode({**WINDOW, "to": AFTER_CLEAR})
            periods = self.request("GET", f"{HABITS}/{SIMPLE}/history?{query}", 200, token=token)["periods"]
            actual = [(row["first_day"], row["completed_count"], row["goal_total"]) for row in periods]
            counts = EXPECTED[SIMPLE][2] + (0, 0)
            goals = (None, None, "2", "3", "3", "3", "3", None, "4")
            expected = list(zip(DATES + (CLEAR_DATE, AFTER_CLEAR), counts, goals, strict=True))
            if actual != expected:
                raise RuntimeError("В базе разошлись даты действия цели или прежние отметки.")
        finally:
            verify_session_revoked(self.request, token)
