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
TOKEN_FILE = ROOT / ".build/dev/token"


def available_port():
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        return listener.getsockname()[1]


def request(env, path, method="GET", payload=None, operation=None):
    headers = {"Authorization": f"Bearer {env['DAILY_DEV_TOKEN']}"}
    if payload is not None:
        headers["Content-Type"] = "application/json"
    if operation is not None:
        headers["Idempotency-Key"] = operation
    body = json.dumps(payload).encode() if payload is not None else None
    address = f"http://{env['DAILY_HTTP_ADDR']}{path}"
    with urlopen(Request(address, data=body, headers=headers, method=method), timeout=3) as response:
        return response.status, json.load(response)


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
                    env["DAILY_DEV_TOKEN"] = TOKEN_FILE.read_text().strip()
                    assert stat.S_IMODE(TOKEN_FILE.stat().st_mode) == 0o600
                    request(env, SUMMARY_PATH)
                    break
                except HTTPError:
                    raise
                except (FileNotFoundError, URLError, TimeoutError):
                    time.sleep(0.2)
            else:
                log.seek(0)
                raise RuntimeError(f"Development server did not start:\n{log.read().decode(errors='replace')}")
            yield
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
    with server(env):
        status, original = request(env, "/v1/meals", "POST", payload, "smoke-create")
        assert (status, original["revision"], original["protein_mg"]) == (201, 1, 7000), original
        meal_path = f"/v1/meals/{original['id']}"
        status, corrected = request(env, f"{meal_path}/portion", "PATCH", edit, "smoke-edit")
        assert (status, corrected["revision"], corrected["protein_mg"]) == (200, 2, 3500), corrected

    with server(env):
        assert request(env, f"{meal_path}/portion", "PATCH", edit, "smoke-edit") == (200, corrected)
        assert request(env, meal_path) == (200, corrected)
        status, revisions = request(env, f"{meal_path}/revisions")
        assert (status, [row["grams"] for row in revisions]) == (200, [56, 28]), revisions
        assert request(env, SUMMARY_PATH) == (200, {
            "date": DATE, "meal_count": 1, "meals_with_protein": 1, "known_protein_mg": 3500,
        })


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
    print("Development startup and database persistence verified across two server processes.")


if __name__ == "__main__":
    main()
