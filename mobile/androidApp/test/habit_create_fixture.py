"""Verify creation and exact replay against an isolated demo database."""

import json
from threading import Lock
from urllib.parse import parse_qs, urlencode, urlsplit
from uuid import UUID

from demo import sign_in, verify_session_revoked
from habit_fixture import CONTROL, DATES, HABITS, TODAY, WINDOW, HeldHabitReply, forward_habit_request


FIRST = "Крем для рук"
SECOND = "Прогулка"


class HabitCreationRelay:
    def __init__(self, backend_port, request, credential):
        self.backend_port = backend_port
        self.request = request
        self.credential = credential
        self.lock = Lock()
        self.creates = []
        self.marks = []
        self.reads = []
        self.sign_outs = []
        self.first_id = None
        self.hold = None
        self.drop_count = 0
        self.allow_retry = False

    def handle(self, handler):
        method = handler.command
        url = urlsplit(handler.path)
        if url.path.startswith(CONTROL):
            self.control(handler, url.path.removeprefix(CONTROL))
            return
        payload, status, body, mime = forward_habit_request(self.backend_port, handler)

        hold = None
        drop = False
        with self.lock:
            if method == "PUT" and url.path.startswith(f"{HABITS}/"):
                if "/completions/" in url.path:
                    self.marks.append((url.path, payload, status))
                else:
                    self.creates.append((url.path, payload, status))
                    if status in (200, 201):
                        receipt = json.loads(body)
                        if receipt["name"] == FIRST:
                            self.first_id = self.first_id or receipt["id"]
                            drop = not self.allow_retry
                            if drop:
                                self.drop_count += 1
                        elif receipt["name"] == SECOND and status == 201:
                            hold = self.hold = HeldHabitReply(receipt["id"])
                            hold.waiting.set()
            if method == "GET" and url.path.startswith(HABITS):
                self.reads.append((url.path, parse_qs(url.query), status))
            if method == "DELETE" and url.path == "/v1/auth/session":
                self.sign_outs.append(status)

        if drop:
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
                hold.completed.set()

    def control(self, handler, action):
        with self.lock:
            hold = self.hold
            if handler.command == "GET" and action == "created" and self.first_id:
                handler.respond(200, json.dumps({"id": self.first_id}).encode(), "application/json")
                return
            if handler.command == "GET" and action == "status":
                state = {"waiting": bool(hold and hold.waiting.is_set() and not hold.completed.is_set()),
                         "completed": bool(hold and hold.completed.is_set())}
                handler.respond(200, json.dumps(state).encode(), "application/json")
                return
            if handler.command == "POST" and action == "allow_retry" and self.drop_count and not self.allow_retry:
                self.allow_retry = True
                handler.respond(204)
                return
            if (handler.command == "POST" and action == "release" and hold and hold.waiting.is_set()
                    and not hold.completed.is_set() and not hold.released.is_set()):
                hold.released.set()
                handler.respond(204)
                return
        handler.respond(409)

    def verify(self):
        hold = self.hold
        if not hold or not hold.released.is_set() or not hold.completed.is_set() or self.sign_outs != [204]:
            raise RuntimeError("Не подтверждён выход до доставки результата второй записи.")
        if not self.first_id or self.first_id == hold.habit or not self.allow_retry or not self.drop_count:
            raise RuntimeError("Ожидались две разные записи и явный повтор после потерянного ответа.")
        first_path = f"{HABITS}/{self.first_id}"
        second_path = f"{HABITS}/{hold.habit}"
        first_payload = self.creates[0][1]
        last_payload = self.creates[-1][1]
        expected_creates = [(first_path, first_payload, 201)]
        expected_creates.extend([(first_path, first_payload, 200)] * self.drop_count)
        expected_creates.append((second_path, last_payload, 201))
        if (self.creates != expected_creates or json.loads(first_payload or b"{}") != {"name": FIRST}
                or json.loads(last_payload or b"{}") != {"name": SECOND}):
            raise RuntimeError("Изменились адрес, тело повтора или число запросов создания.")
        if len(self.marks) != 1:
            raise RuntimeError("Ожидалась одна отметка первой привычки.")
        path, body, status = self.marks[0]
        prefix = f"{first_path}/completions/"
        completion_id = path.removeprefix(prefix)
        if (not path.startswith(prefix) or completion_id != str(UUID(completion_id))
                or status != 204 or json.loads(body or b"{}") != {"date": TODAY}):
            raise RuntimeError("Сохранилась отметка другой привычки или даты.")
        query = {key: [value] for key, value in WINDOW.items()}
        expected_reads = [(HABITS, {"limit": ["2"]}, 200)] + [(first_path + "/history", query, 200)] * 2
        if self.reads != expected_reads:
            raise RuntimeError("Ожидались загрузка списка и два чтения недели первой привычки.")
        self.verify_persisted(hold.habit)

    def verify_persisted(self, second_id):
        token = sign_in(self.request, self.credential, expected_account="local-development")
        try:
            page = self.request("GET", HABITS, 200, token=token)
            actual = sorted((habit["id"], habit["name"], habit["kind"]) for habit in page["habits"])
            expected = sorted(((self.first_id, FIRST, "simple"), (second_id, SECOND, "simple")))
            if page["next_after"] is not None or actual != expected:
                raise RuntimeError("После повтора ожидалась ровно одна первая привычка и отдельная вторая.")
            for habit_id in (self.first_id, second_id):
                path = f"{HABITS}/{habit_id}/history?{urlencode(WINDOW)}"
                periods = self.request("GET", path, 200, token=token)["periods"]
                actual = [(day["first_day"], day["completed_count"], day["goal_total"]) for day in periods]
                expected = [(day, int(habit_id == self.first_id and day == TODAY), None) for day in DATES]
                if actual != expected:
                    raise RuntimeError("В базе ожидалась одна отметка первой привычки за выбранный день.")
        finally:
            verify_session_revoked(self.request, token)
