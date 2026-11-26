#!/usr/bin/env python3
"""Check the development entry point with synthetic data and a server restart."""

from contextlib import contextmanager
import json
import os
from pathlib import Path
import secrets
import socket
import stat
import subprocess
import tempfile
import time
from urllib.error import HTTPError, URLError
from urllib.request import Request, urlopen


ROOT = Path(__file__).resolve().parents[1]
DATE = "2026-11-24"
SUMMARY_PATH = f"/v1/nutrition/days/{DATE}"
SNAPSHOT_PATH = "/v1/sync/snapshot"
CHANGES_PATH = "/v1/sync/changes"
TOKEN_FILE = ROOT / ".build/dev/token"


def available_port():
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        return listener.getsockname()[1]


def request(env, path, method="GET", payload=None, operation=None, token=None):
    headers = {"Authorization": f"Bearer {token}"} if token else {}
    if payload is not None:
        headers["Content-Type"] = "application/json"
    if operation is not None:
        headers["Idempotency-Key"] = operation
    body = json.dumps(payload).encode() if payload is not None else None
    address = f"http://{env['DAILY_HTTP_ADDR']}{path}"
    with urlopen(Request(address, data=body, headers=headers, method=method), timeout=3) as response:
        return response.status, None if response.status == 204 else json.load(response)


def login(env):
    credential = TOKEN_FILE.read_text().strip()
    status, session = request(env, "/v1/auth/sessions", "POST", {"credential": credential})
    assert status == 201
    return session


@contextmanager
def server(env):
    launch_env = dict(env)
    launch_env.pop("DAILY_DEV_TOKEN", None)
    with tempfile.TemporaryFile(mode="w+b") as log:
        process = subprocess.Popen([ROOT / "scripts/dev.sh"], cwd=ROOT.parent, env=launch_env, stdout=log, stderr=log)
        try:
            deadline = time.monotonic() + 120
            while time.monotonic() < deadline and process.poll() is None:
                try:
                    if TOKEN_FILE.is_symlink():
                        raise RuntimeError("Expected a regular development token file")
                    assert stat.S_IMODE(TOKEN_FILE.stat().st_mode) == 0o600
                    session = login(env)
                    break
                except HTTPError:
                    raise
                except (FileNotFoundError, URLError, TimeoutError):
                    time.sleep(0.2)
            else:
                log.seek(0)
                raise RuntimeError(f"Development server did not start:\n{log.read().decode(errors='replace')}")
            yield session
        finally:
            if process.poll() is None:
                process.terminate()
                try:
                    process.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait()
                    raise


def smoke(env):
    payload = {"name": "Тестовый попкорн", "date": DATE, "grams": 56, "protein_mg_per_100g": 12500}
    edit = {"revision": 1, "grams": 28}
    with server(env) as first_session:
        first_token = first_session["access_token"]
        assert request(env, SNAPSHOT_PATH, token=first_token) == (200, {"cursor": "0", "meals": []})
        status, original = request(env, "/v1/meals", "POST", payload, "smoke-create", token=first_token)
        assert (status, original["revision"], original["protein_mg"]) == (201, 1, 7000), original
        meal_path = f"/v1/meals/{original['id']}"
        status, corrected = request(env, f"{meal_path}/portion", "PATCH", edit, "smoke-edit", token=first_token)
        assert (status, corrected["revision"], corrected["protein_mg"]) == (200, 2, 3500), corrected

    with server(env) as second_session:
        second_token = second_session["access_token"]
        assert second_session["account_id"] == first_session["account_id"]
        assert second_token != first_token
        assert request(env, meal_path, token=first_token) == (200, corrected)
        assert request(env, f"{meal_path}/portion", "PATCH", edit, "smoke-edit", token=second_token) == (200, corrected)
        assert request(env, "/v1/auth/session", "DELETE", token=first_token) == (204, None)
        try:
            request(env, meal_path, token=first_token)
        except HTTPError as error:
            assert error.code == 401
        else:
            raise AssertionError("A revoked session still has access")
        assert request(env, meal_path, token=second_token) == (200, corrected)
        status, revisions = request(env, f"{meal_path}/revisions", token=second_token)
        assert (status, [row["grams"] for row in revisions]) == (200, [56, 28]), revisions
        assert request(env, SUMMARY_PATH, token=second_token) == (200, {
            "date": DATE, "meal_count": 1, "meals_with_protein": 1, "known_protein_mg": 3500,
            "total_protein_mg": {"min": 3500, "max": 3500},
        })
        assert request(env, SNAPSHOT_PATH, token=second_token) == (200, {"cursor": "2", "meals": [corrected]})
        for after, cursor, has_more, meal in [
            ("0", "1", True, original),
            ("1", "2", False, corrected),
        ]:
            assert request(env, f"{CHANGES_PATH}?after={after}&limit=1", token=second_token) == (200, {
                "cursor": cursor,
                "has_more": has_more,
                "changes": [{"cursor": cursor, "kind": "upsert", "meal_id": meal["id"], "meal": meal}],
            })

        for _ in range(2):
            assert request(env, f"{meal_path}?revision=2", "DELETE", operation="smoke-delete",
                           token=second_token) == (204, None)
        assert request(env, f"{CHANGES_PATH}?after=2", token=second_token) == (200, {
            "cursor": "3",
            "has_more": False,
            "changes": [{"cursor": "3", "kind": "delete", "meal_id": corrected["id"]}],
        })
        assert request(env, SNAPSHOT_PATH, token=second_token) == (200, {"cursor": "3", "meals": []})


def main():
    env = dict(os.environ, DAILY_HTTP_ADDR=f"127.0.0.1:{available_port()}")
    env.pop("DAILY_DATABASE_URL", None)
    if dsn := env.get("DAILY_SMOKE_DATABASE_URL"):
        env["DAILY_DATABASE_URL"] = dsn
        smoke(env)
    else:
        env["COMPOSE_PROJECT_NAME"] = f"lately-smoke-{secrets.token_hex(6)}"
        env["DAILY_DEV_DB_PORT"] = str(available_port())
        try:
            smoke(env)
        finally:
            subprocess.run(
                ["docker", "compose", "-f", "compose.yaml", "down", "--volumes"],
                cwd=ROOT, env=env, check=True, timeout=30,
            )
    print("Development sessions, isolated logout and meal synchronization verified across two server processes.")


if __name__ == "__main__":
    main()
