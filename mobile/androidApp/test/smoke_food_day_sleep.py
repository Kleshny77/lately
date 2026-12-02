#!/usr/bin/env python3
"""Check the real Android food-day screen and account totals with synthetic sleep."""

import argparse
from datetime import datetime, timedelta
import hashlib
import json
from pathlib import Path
import secrets
from tempfile import TemporaryDirectory
from time import monotonic, sleep
from types import SimpleNamespace
from urllib.parse import urlencode
from urllib.request import Request, urlopen
from zoneinfo import ZoneInfo

from smoke_history import Demo, RUNNER, adb, require_emulator, sign_in, verify_instrumentation
from smoke_weight import build_fixture, run_adb
from demo import API_ADDRESS_LOG, POSTGRES_PORT, POSTGRES_USER


FIXTURE_PACKAGE = "test.lately.sleepfixture"
DEMO_PACKAGE = "personal.lately.android.demo"
TEST_CLASS = "app.history.android.LiveDemoFoodDaySleepTest"
READ_SLEEP = "android.permission.health.READ_SLEEP"
WRITE_SLEEP = "android.permission.health.WRITE_SLEEP"
ZONE = ZoneInfo("Europe/Moscow")
SCENARIOS = (
    ("before", None, ((2, 12000), (0, None))),
    ("confirmed", "00:45", ((0, None), (2, 12000))),
    ("corrected", "01:15", ((1, 5000), (1, 7000))),
    ("withdrawn", None, ((2, 12000), (0, None))),
)


class SleepDemo(Demo):
    def __init__(self):
        super().__init__(SimpleNamespace(requested=False))
        self.mcp_key = "mcp_read_" + secrets.token_urlsafe(32)

    def start_api(self, binary, credential, log):
        options = urlencode({
            "host": self.socket_dir, "port": POSTGRES_PORT, "user": POSTGRES_USER,
            "sslmode": "disable", "timezone": "UTC", "passfile": self.directory / "no-passfile",
        })
        self.server = self.start_process([binary], {
            "DAILY_DATABASE_URL": f"postgresql:///postgres?{options}",
            "DAILY_HTTP_ADDR": "127.0.0.1:0",
            "DAILY_AUTH_MODE": "development", "DAILY_DEV_TOKEN": credential,
            "DAILY_MCP_READ_TOKEN_SHA256": hashlib.sha256(self.mcp_key.encode()).hexdigest(),
        }, log)
        return int(self.wait_for_log(self.server, log, API_ADDRESS_LOG, "Sleep API", 30)[1])

    def mcp(self, port, date):
        body = {"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {
            "name": "get_food_day_summary", "arguments": {"date": str(date)},
        }}
        request = Request(f"http://127.0.0.1:{port}/mcp", data=json.dumps(body).encode(), headers={
            "Authorization": "Bearer " + self.mcp_key, "Content-Type": "application/json",
            "Accept": "application/json, text/event-stream", "MCP-Protocol-Version": "2025-06-18",
        })
        with urlopen(request, timeout=15) as result:
            return json.load(result)["result"]["structuredContent"]


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def write_system_sleep(serial, date, phase):
    run = secrets.token_hex(6)
    result = run_adb(serial, "shell", "am", "start", "-n", f"{FIXTURE_PACKAGE}/.SleepFixtureActivity",
                     "--es", "date", str(date), "--es", "phase", phase, "--es", "run", run)
    require("Error" not in result, "The synthetic Health Connect activity did not launch.")
    deadline = monotonic() + 10
    while monotonic() < deadline:
        for line in run_adb(serial, "logcat", "-d", "-s", "LatelySleepFixture:I").splitlines():
            if marker := line.partition(run + " ")[2]:
                require(marker == "OK", f"System Health Connect fixture {phase}: {marker}")
                return
        sleep(0.1)
    raise RuntimeError(f"No response from the synthetic Health Connect fixture for {phase}.")


def instrument(serial, port, credential, date, phase):
    print(f"Android UI phase: {phase}", flush=True)
    result = adb(serial, "shell", "am", "instrument", "-w", "-r", "-e", "class", TEST_CLASS,
                 "-e", "sleep_origin", f"http://10.0.2.2:{port}", "-e", "sleep_credential", credential,
                 "-e", "sleep_date", str(date), "-e", "sleep_phase", phase, RUNNER, timeout=160)
    verify_instrumentation(serial, result, credential, {TEST_CLASS}, f"Android food-day UI failed: {phase}")


def check_scenarios(serial, demo, app):
    port, _, credential, _ = demo.start_backend(wal_segment_size_mb=1)
    request = demo.request_for(port)
    token = sign_in(request, credential, expected_account="local-development")
    date = datetime.now(ZONE).date() - timedelta(days=1)
    previous = date - timedelta(days=1)
    for index, (at, protein) in enumerate((("01:00", 5000), ("01:30", 7000))):
        request("POST", "/v1/meals", 201, {
            "name": f"Демо: приём {index + 1}", "date": str(date), "grams": 100,
            "protein_mg_per_100g": protein, "consumed_at": f"{date}T{at}:00+03:00",
        }, token, f"synthetic-food-day-sleep-meal-{index}")

    snapshot_path = "/v1/sync/snapshot"
    calendar_path = f"/v1/nutrition/days/{date}"
    baseline = request("GET", snapshot_path, 200, token=token)
    calendar = request("GET", calendar_path, 200, token=token)
    for revision, (phase, onset, expected) in enumerate(SCENARIOS):
        if phase == "confirmed":
            run_adb(serial, "shell", "pm", "grant", app, READ_SLEEP)
            write_system_sleep(serial, date, "confirm")
        elif phase == "corrected":
            write_system_sleep(serial, date, "correct")
        instrument(serial, port, credential, date, phase)

        settings = request("GET", "/v1/nutrition/food-day-settings", 200, token=token)
        require(settings == {"time_zone": ZONE.key, "bedtime": None}, "Settings changed unexpectedly.")
        boundary = request("GET", f"/v1/nutrition/food-day-boundaries/{date}", 200, token=token)
        stored = boundary.get("starts_at")
        expected_start = datetime.fromisoformat(f"{date}T{onset}:00+03:00") if onset else None
        actual_start = datetime.fromisoformat(stored.replace("Z", "+00:00")) if stored else None
        require(boundary["revision"] == revision and boundary["date"] == str(date) and
                actual_start == expected_start, f"{phase}: boundary/version does not match ({boundary}).")
        if onset:
            require(boundary.get("time_zone") == ZONE.key, f"{phase}: boundary zone differs.")
        actual = []
        for label in (previous, date):
            rest = request("GET", f"/v1/nutrition/food-days/{label}", 200, token=token)
            require(rest == demo.mcp(port, label), f"{phase}: REST and MCP disagree for {label}.")
            actual.append((rest["meal_count"], rest["known_protein_mg"]))
        require(tuple(actual) == expected, f"{phase}: expected {expected}, got {actual}.")
        require(request("GET", snapshot_path, 200, token=token) == baseline and
                request("GET", calendar_path, 200, token=token) == calendar,
                f"{phase}: original meals or calendar report changed.")
        print(f"Android UI + REST=MCP ({phase}): previous={actual[0]}, current={actual[1]}, "
              "original meals and calendar unchanged.", flush=True)


def smoke(serial):
    require_emulator(serial)
    require(int(run_adb(serial, "shell", "getprop", "ro.build.version.sdk")) >= 34,
            "An emulator with the system Health Connect provider is required.")
    with TemporaryDirectory(prefix="lately-sleep-fixture-") as directory:
        apk = build_fixture(Path(directory), "sleep")
        demo = SleepDemo()
        installed = False
        try:
            run_adb(serial, "install", str(apk))
            installed = True
            run_adb(serial, "shell", "pm", "grant", FIXTURE_PACKAGE, WRITE_SLEEP)
            # This fresh emulator has no read grant during the first screen check.
            check_scenarios(serial, demo, DEMO_PACKAGE)
        finally:
            try:
                if installed:
                    run_adb(serial, "uninstall", FIXTURE_PACKAGE)
            finally:
                require(demo.close(), "The isolated test API and PostgreSQL did not stop.")
                print("Isolated test API and PostgreSQL stopped.", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--serial", default="emulator-5554")
    smoke(parser.parse_args().serial)
