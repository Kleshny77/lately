"""Verify ordered compound habit creation and replay on the Android demo stand."""

import json
from threading import Lock
from urllib.parse import parse_qs, urlencode, urlsplit
from uuid import UUID

from demo import sign_in, verify_session_revoked
from habit_fixture import CONTROL, DATES, HABITS, TODAY, WINDOW, forward_habit_request


NAME = "Зубы"
PART_NAMES = ("Утро", "Вечер", "После обеда")
DUPLICATE_NAMES = ("Утро", " Утро ", PART_NAMES[2])


class CompoundHabitCreationRelay:
    def __init__(self, backend_port, request, credential, existing):
        self.backend_port = backend_port
        self.request = request
        self.credential = credential
        self.existing = existing
        self.lock = Lock()
        self.hold = None
        self.creates = []
        self.receipts = []
        self.marks = []
        self.reads = []
        self.sign_outs = []
        self.drop_count = 0
        self.allow_retry = False

    def handle(self, handler):
        method = handler.command
        url = urlsplit(handler.path)
        if url.path.startswith(CONTROL):
            self.control(handler, url.path.removeprefix(CONTROL))
            return
        payload, status, body, mime = forward_habit_request(self.backend_port, handler)

        drop = False
        with self.lock:
            if method == "PUT" and url.path.startswith(f"{HABITS}/"):
                if url.path.endswith("/compound"):
                    self.creates.append((url.path, payload, status))
                    if status in (200, 201):
                        self.receipts.append(json.loads(body))
                        drop = not self.allow_retry
                        if drop:
                            self.drop_count += 1
                else:
                    self.marks.append((url.path, payload, status))
            if method == "GET" and url.path.startswith(HABITS):
                self.reads.append((url.path, parse_qs(url.query), status))
            if method == "DELETE" and url.path == "/v1/auth/session":
                self.sign_outs.append(status)
        if drop:
            handler.close_connection = True
            return
        handler.respond(status, body, mime)

    def control(self, handler, action):
        with self.lock:
            if handler.command == "GET" and action == "created" and self.receipts:
                handler.respond(200, json.dumps(self.receipts[0]).encode(), "application/json")
                return
            if handler.command == "POST" and action == "allow_retry" and self.drop_count and not self.allow_retry:
                self.allow_retry = True
                handler.respond(204)
                return
        handler.respond(409)

    def verify(self):
        if not self.allow_retry or not self.drop_count or len(self.creates) < 3 or self.sign_outs != [204]:
            raise RuntimeError("Ожидались отказ, потерянный ответ, явный повтор и выход со стенда.")
        receipt = self.receipts[0]
        habit_id = receipt["id"]
        path = f"{HABITS}/{habit_id}"
        part_ids = tuple(part["id"] for part in receipt["parts"])
        if (habit_id != str(UUID(habit_id)) or receipt["name"] != NAME or receipt["start_date"] != TODAY
                or tuple(part["name"] for part in receipt["parts"]) != PART_NAMES
                or len(set(part_ids)) != len(PART_NAMES) or any(part != str(UUID(part)) for part in part_ids)
                or any(accepted != receipt for accepted in self.receipts)):
            raise RuntimeError("Разошлись дата, порядок или ID подтверждённых частей.")

        rejected, *accepted = self.creates
        bad_path, bad_body, bad_status = rejected
        bad_id = bad_path.removeprefix(f"{HABITS}/").removesuffix("/compound")
        body = accepted[0][1]
        statuses = [201] + [200] * self.drop_count
        if (bad_status != 400 or bad_id != str(UUID(bad_id)) or bad_id == habit_id
                or json.loads(bad_body or b"{}") != {"name": NAME, "start_date": TODAY, "parts": list(DUPLICATE_NAMES)}
                or json.loads(body or b"{}") != {"name": NAME, "start_date": TODAY, "parts": list(PART_NAMES)}
                or accepted != [(path + "/compound", body, status) for status in statuses]):
            raise RuntimeError("Не совпали данные отказа или точного повтора создания.")

        week = (path + "/history", {key: [value] for key, value in WINDOW.items()}, 200)
        parts = (path + "/parts", {"date": [TODAY]}, 200)
        expected_reads = [(HABITS, {"limit": ["2"]}, 200), week, parts, parts, week]
        if self.reads != expected_reads or self.marks != [(f"{path}/parts/{part_ids[0]}/completions/{TODAY}", None, 204)]:
            raise RuntimeError("Ожидались неделя, чтение частей и одна отметка первой части.")
        self.verify_persisted(habit_id, part_ids)

    def verify_persisted(self, habit_id, part_ids):
        path = f"{HABITS}/{habit_id}"
        token = sign_in(self.request, self.credential, expected_account="local-development")
        try:
            page = self.request("GET", HABITS, 200, token=token)
            actual = sorted((habit["id"], habit["name"], habit["kind"]) for habit in page["habits"])
            expected = sorted((*self.existing, (habit_id, NAME, "compound")))
            if page["next_after"] is not None or actual != expected:
                raise RuntimeError("Ожидалась одна составная привычка и две прежние простые.")
            for date, states, goal in ((TODAY, (True, False, False), 3), (DATES[1], (False,) * 3, None)):
                result = self.request("GET", f"{path}/parts?date={date}", 200, token=token)
                actual = [(part["id"], part["name"], part["completed"]) for part in result["parts"]]
                if ((result["date"], result["completed_count"], result["goal"]) != (date, sum(states), goal)
                        or actual != list(zip(part_ids, PART_NAMES, states, strict=True))):
                    raise RuntimeError("Сохранённые части или их отметки не совпали с результатом сценария.")
            periods = self.request("GET", f"{path}/history?{urlencode(WINDOW)}", 200, token=token)["periods"]
            actual = [(day["first_day"], day["completed_count"], day["goal_total"]) for day in periods]
            expected = [(day, int(day == TODAY), "3" if day >= TODAY else None) for day in DATES]
            if actual != expected:
                raise RuntimeError("В неделе ожидалась одна отметка и цель только с даты начала.")
            for (simple_id, _, _), count in zip(self.existing, (1, 0), strict=True):
                simple_path = f"{HABITS}/{simple_id}/history?{urlencode(WINDOW)}"
                periods = self.request("GET", simple_path, 200, token=token)["periods"]
                actual = [(day["first_day"], day["completed_count"], day["goal_total"]) for day in periods]
                expected = [(day, count if day == TODAY else 0, None) for day in DATES]
                if actual != expected:
                    raise RuntimeError("Изменились отметки ранее созданной простой привычки.")
        finally:
            verify_session_revoked(self.request, token)
