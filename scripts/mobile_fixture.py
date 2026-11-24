#!/usr/bin/env python3
"""Loopback-only fixture for the native mobile smoke tests."""

from datetime import datetime, timedelta, timezone
from base64 import urlsafe_b64encode
from http import HTTPStatus
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from threading import Event
from urllib.parse import parse_qs, urlsplit


MEAL = {
    "id": "635112af-c648-447b-8898-1a54b317eca9",
    "name": "Проверка истории",
    "date": "2026-11-24",
    "recorded_at": "2026-11-24T14:03:00Z",
    "grams": 28,
    "protein_mg_per_100g": 12500,
    "protein_mg": 3500,
    "revision": 2,
}
TEST_CREDENTIAL = "mobile-smoke-key"
SESSION_TOKEN = urlsafe_b64encode(bytes([7]) * 32).decode().rstrip("=")
offline = Event()


class FixtureHandler(BaseHTTPRequestHandler):
    def reply(self, status, payload=None):
        data = json.dumps(payload).encode() if payload is not None else b""
        self.send_response(status)
        self.send_header("Cache-Control", "no-store")
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        if data:
            self.wfile.write(data)

    def has_session(self):
        if self.headers.get("Authorization") == f"Bearer {SESSION_TOKEN}":
            return True
        self.reply(HTTPStatus.UNAUTHORIZED, {"code": "unauthorized"})
        return False

    def do_POST(self):
        if self.path == "/test/online":
            offline.clear()
            self.reply(HTTPStatus.NO_CONTENT)
            return
        if self.path == "/test/offline":
            offline.set()
            self.reply(HTTPStatus.NO_CONTENT)
            return
        if offline.is_set():
            self.close_connection = True
            return
        if self.path != "/v1/auth/sessions":
            self.reply(HTTPStatus.NOT_FOUND)
            return
        length = min(int(self.headers.get("Content-Length", 0)), 16384)
        try:
            credential = json.loads(self.rfile.read(length))["credential"]
        except (ValueError, TypeError, KeyError):
            self.reply(HTTPStatus.BAD_REQUEST)
            return
        if credential != TEST_CREDENTIAL:
            self.reply(HTTPStatus.UNAUTHORIZED, {"code": "unauthorized"})
            return
        self.reply(
            HTTPStatus.CREATED,
            {
                "account_id": "local-development",
                "access_token": SESSION_TOKEN,
                "expires_at": (datetime.now(timezone.utc) + timedelta(hours=1)).isoformat(),
            },
        )

    def do_GET(self):
        path = urlsplit(self.path)
        if path.path == "/test/health":
            self.reply(HTTPStatus.OK, {"ready": True})
            return
        if offline.is_set():
            self.close_connection = True
            return
        if not self.has_session():
            return
        if path.path == "/v1/sync/snapshot":
            self.reply(HTTPStatus.OK, {"cursor": "2", "meals": [MEAL]})
        elif path.path == "/v1/sync/changes":
            if parse_qs(path.query).get("after") != ["2"]:
                self.reply(HTTPStatus.GONE, {"code": "snapshot_required"})
                return
            self.reply(HTTPStatus.OK, {"cursor": "2", "has_more": False, "changes": []})
        else:
            self.reply(HTTPStatus.NOT_FOUND)

    def do_DELETE(self):
        if offline.is_set():
            self.close_connection = True
            return
        if self.path == "/v1/auth/session" and self.has_session():
            self.reply(HTTPStatus.NO_CONTENT)
        elif self.path != "/v1/auth/session":
            self.reply(HTTPStatus.NOT_FOUND)


if __name__ == "__main__":
    with ThreadingHTTPServer(("127.0.0.1", 8765), FixtureHandler) as server:
        server.serve_forever()
