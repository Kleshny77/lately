#!/usr/bin/env python3
"""Check the real Android food-day screen and account totals with synthetic sleep."""

import argparse
from datetime import datetime, time, timedelta, timezone
import hashlib
import json
from pathlib import Path
import re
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


def fixture_logs(serial, launched_at, include_task_manager=False):
    selectors = ["LatelySleepFixture:I", "AndroidRuntime:E"]
    if include_task_manager:
        selectors.append("ActivityTaskManager:I")
    report = adb(serial, "logcat", "-d", "-v", "epoch", "-s", *selectors, timeout=8)
    if report.returncode:
        return []
    lines = []
    for line in report.stdout.splitlines():
        stamp = re.match(r"^\s*(\d+(?:\.\d+)?)\s", line)
        if stamp and float(stamp[1]) >= launched_at:
            lines.append(line)
    return lines


def write_system_sleep(serial, date, phase, **times):
    run = secrets.token_hex(6)
    launched_at = int(run_adb(serial, "shell", "date", "+%s"))
    extras = [component for key, value in times.items() for component in ("--es", key, utc(value))]
    launch_output = ""
    last_stage = "activity not observed"
    try:
        # Force-stop only this disposable writer to guarantee a fresh onCreate for each explicit phase.
        launch = adb(serial, "shell", "am", "start", "-S", "-W", "-n", f"{FIXTURE_PACKAGE}/.SleepFixtureActivity",
                     "--es", "date", str(date), "--es", "phase", phase, "--es", "run", run, *extras, timeout=35)
        launch_output = (launch.stdout + launch.stderr).strip()
        require(launch.returncode == 0 and "Error" not in launch_output and "Status: ok" in launch_output,
                f"Activity launch failed for {phase}")
        deadline = monotonic() + 35
        while monotonic() < deadline:
            lines = fixture_logs(serial, launched_at)
            for line in lines:
                if marker := line.partition(run + " ")[2]:
                    if marker.startswith("RESULT "):
                        result = marker.removeprefix("RESULT ")
                        require(result == "OK" or result.startswith("OK ["),
                                f"Health Connect fixture {phase}: {result}")
                        return result
                    last_stage = marker
            require(not any(f"Process: {FIXTURE_PACKAGE}," in line for line in lines),
                    f"Health Connect fixture process crashed during {phase}")
            sleep(0.35)
        raise RuntimeError(f"No response after {last_stage} for {phase}")
    except RuntimeError as error:
        print(f"Fixture {phase} launch: {launch_output or '(no activity response)'}", flush=True)
        try:
            records = fixture_logs(serial, launched_at, include_task_manager=True)
            related = [line for line in records if "AndroidRuntime" in line or "LatelySleepFixture" in line
                       or FIXTURE_PACKAGE in line]
            for line in related[-60:]:
                print(line, flush=True)
        except RuntimeError as log_error:
            print(f"Could not read fixture diagnostics: {log_error}", flush=True)
        raise RuntimeError(f"{error} (last fixture stage: {last_stage})") from None


def process_crashed_before_test(result):
    output = result.stdout + "\n" + result.stderr
    return ("INSTRUMENTATION_RESULT: shortMsg=Process crashed." in output and
            not re.search(r"^(?:INSTRUMENTATION_STATUS: (?:class|test|current|sleep_probe_[a-z_]+)=|"
                          r"INSTRUMENTATION_STATUS_CODE: 1\s*$)", output, re.M))


def log_instrument_startup_failure(serial, launched_at, credential):
    log_queries = (
        ("logcat", "-d", "-b", "events", "-v", "epoch", "-s",
         "am_proc_start:I", "am_proc_died:I", "am_kill:I", "am_crash:I", "am_anr:I"),
        ("logcat", "-d", "-v", "epoch", "-s", "ActivityManager:I", "AndroidRuntime:E"),
    )
    for arguments in log_queries:
        try:
            result = adb(serial, *arguments, timeout=8)
        except RuntimeError as error:
            print(f"Could not read Android process diagnostics: {error}", flush=True)
            continue
        related = []
        for line in result.stdout.splitlines():
            stamp = re.match(r"^\s*(\d+(?:\.\d+)?)\s", line)
            if stamp and float(stamp[1]) >= launched_at and DEMO_PACKAGE in line:
                related.append(line.replace(credential, "[temporary demo key]"))
        for line in related[-24:]:
            print(line, flush=True)


def instrument(serial, port, credential, date, phase, target=None, *, retry_read_startup=None):
    print(f"Android UI phase: {phase}", flush=True)
    command = ("shell", "am", "instrument", "-w", "-r", "-e", "class", TEST_CLASS,
               "-e", "sleep_origin", f"http://10.0.2.2:{port}", "-e", "sleep_credential", credential,
               "-e", "sleep_date", str(date), "-e", "sleep_phase", phase,
               "-e", "sleep_probe_target", target or "unused", RUNNER)
    launched_at = int(run_adb(serial, "shell", "date", "+%s"))
    result = adb(serial, *command, timeout=160)
    if process_crashed_before_test(result):
        print(f"Instrumentation process crashed before a test started ({phase}).", flush=True)
        log_instrument_startup_failure(serial, launched_at, credential)
        if retry_read_startup is not None:
            require(phase in {"probe-read", "probe-incomplete-history"},
                    "Startup retry is restricted to a passive read.")
            retry_read_startup()
            run_adb(serial, "shell", "am", "force-stop", DEMO_PACKAGE)
            print("Boundary unchanged. Retry only the passive screen read after the startup crash.", flush=True)
            launched_at = int(run_adb(serial, "shell", "date", "+%s"))
            result = adb(serial, *command, timeout=160)
            if process_crashed_before_test(result):
                log_instrument_startup_failure(serial, launched_at, credential)
    verify_instrumentation(serial, result, credential, {TEST_CLASS}, f"Android food-day UI failed: {phase}")
    return dict(re.findall(r"^INSTRUMENTATION_STATUS: sleep_probe_(\w+)=(.*)$", result.stdout, re.M))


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



def utc(value):
    return value.astimezone(timezone.utc).isoformat().replace("+00:00", "Z")


def grant_cutoff(serial):
    start = int(run_adb(serial, "shell", "date", "+%s"))
    run_adb(serial, "shell", "pm", "grant", DEMO_PACKAGE, READ_SLEEP)
    end = int(run_adb(serial, "shell", "date", "+%s")) + 1
    return tuple(datetime.fromtimestamp(epoch, ZONE) - timedelta(days=30) for epoch in (start, end))


def historical_pair(cutoff):
    first_cutoff, last_cutoff = cutoff
    date = first_cutoff.date()
    if first_cutoff.time() >= time(12):
        date += timedelta(days=1)
    start = datetime.combine(date - timedelta(days=1), time(12), ZONE)
    end = datetime.combine(date, time(12), ZONE)
    # Keep both main-sleep-length fixtures inside one query window and off the cutoff.
    earlier_end = first_cutoff.replace(second=0, microsecond=0) - timedelta(minutes=15)
    earlier = max(start + timedelta(minutes=5), earlier_end - timedelta(hours=4))
    later = last_cutoff.replace(second=0, microsecond=0) + timedelta(minutes=16)
    later_end = min(end - timedelta(minutes=5), later + timedelta(hours=4))
    require(start <= earlier <= earlier_end - timedelta(hours=2) < earlier_end < first_cutoff
            <= last_cutoff < later <= later_end - timedelta(hours=2) < later_end < end,
            "Grant fell too close to the query window boundary for two plausible main-sleep records.")
    return date, earlier, earlier_end, later, later_end


def report_probe(serial, port, credential, request, token, date, target, label, failures,
                 *, retry_read_startup=False):
    route = f"/v1/nutrition/food-day-boundaries/{date}"
    before = request("GET", route, 200, token=token)

    def verify_safe_to_retry():
        require(request("GET", route, 200, token=token) == before,
                "Passive read startup failed and the boundary changed; no retry.")

    passive = instrument(serial, port, credential, date, "probe-read", target,
                         retry_read_startup=verify_safe_to_retry if retry_read_startup else None)
    after_read = request("GET", route, 200, token=token)
    require(passive.get("action") == "not_requested", "No result was emitted for the passive screen read.")
    print(f"{label} passive: candidates={passive.get('candidates')!r}, status={passive.get('read_status')!r}, "
          f"before={before}, after={after_read}", flush=True)
    if after_read != before:
        failures.append(f"{label}: passive read changed saved boundary")
    active = instrument(serial, port, credential, date, "probe-press", target)
    after_press = request("GET", route, 200, token=token)
    require(active.get("action") in {"unavailable", "disabled", "pressed"},
            "No result was emitted for the confirm/correct attempt.")
    print(f"{label} active: candidates={active.get('candidates')!r}, action={active.get('action')}, "
          f"feedback={active.get('feedback')!r}, after={after_press}", flush=True)
    if after_press != after_read:
        failures.append(f"{label}: confirmed invalid boundary via screen")
    if label.startswith("nap/"):
        if passive.get("empty_night") != "true" or passive.get("candidates") != "":
            failures.append(f"{label}: did not show a successfully read night with no main sleep")
        if active.get("empty_night") != "true" or active.get("action") != "unavailable":
            failures.append(f"{label}: sleep confirmation was not excluded after reading a day nap")
    return passive, after_press


def check_partial_history(serial, port, credential, request, token, cutoff, recent_date):
    date, earlier, earlier_end, later, later_end = historical_pair(cutoff)
    ground_truth = write_system_sleep(serial, date, "partial", earlier=earlier, earlier_end=earlier_end,
                                      later=later, later_end=later_end)
    expected_pair = f"OK [{utc(earlier)}, {utc(later)}]"
    require(ground_truth == expected_pair, "Writer did not independently verify both historical records.")
    print(f"Partial-history fixture: grant cutoff between {utc(cutoff[0])} and {utc(cutoff[1])}; "
          f"writer independently read both records {ground_truth}; screen date {date}, "
          f"old {earlier.strftime('%H:%M')}-{earlier_end.strftime('%H:%M')}, "
          f"newer {later.strftime('%H:%M')}-{later_end.strftime('%H:%M')} Moscow.", flush=True)

    route = f"/v1/nutrition/food-day-boundaries/{date}"
    empty = request("GET", route, 200, token=token)
    require(empty["revision"] == 0 and empty["starts_at"] is None, "Expected a new boundary.")

    def verify_blocked_import(label, before, expected_display):
        def verify_safe_to_retry():
            require(request("GET", route, 200, token=token) == before,
                    "Incomplete history probe failed to start and the boundary changed; no retry.")

        result = instrument(serial, port, credential, date, "probe-incomplete-history", utc(later),
                            retry_read_startup=verify_safe_to_retry)
        after = request("GET", route, 200, token=token)
        require(result.get("raw_starts") == utc(later), f"{label}: raw Health Connect clipping was not verified.")
        require(result.get("incomplete_history") == "true" and bool(result.get("read_status")),
                f"{label}: warning or unavailable confirmation was not verified on Android.")
        saved = result.get("saved")
        require(saved is not None and (expected_display in saved if expected_display else saved == ""),
                f"{label}: the saved value displayed on Android differs from the baseline.")
        require(after == before, f"{label}: incomplete history changed the boundary ({before} → {after}).")
        print(f"{label}: raw READ_SLEEP result={result['raw_starts']}; warning={result['read_status']!r}; "
              f"no candidate or confirm button; saved={saved!r}; REST={after}", flush=True)

    verify_blocked_import("partial-history/no-boundary", empty, None)
    proven_onset = datetime.combine(date, time(2, 19), ZONE)
    if proven_onset == later:
        proven_onset += timedelta(minutes=1)
    existing = request("PUT", route, 200, {
        "revision": empty["revision"], "starts_at": utc(proven_onset), "time_zone": ZONE.key,
    }, token)
    require(existing["revision"] == 1 and existing["starts_at"] == utc(proven_onset),
            "Expected a synthetic confirmed boundary.")
    verify_blocked_import("partial-history/existing-boundary", existing, proven_onset.strftime("%H:%M"))

    recent_route = f"/v1/nutrition/food-day-boundaries/{recent_date}"
    recent_before = request("GET", recent_route, 200, token=token)
    require(recent_before["revision"] == 0 and recent_before["starts_at"] is None,
            "Expected a new boundary for the recent night.")
    write_system_sleep(serial, recent_date, "confirm")
    instrument(serial, port, credential, recent_date, "probe-recent")
    recent_after = request("GET", recent_route, 200, token=token)
    recent_onset = datetime.combine(recent_date, time(0, 45), ZONE)
    require(recent_after == recent_before | {
        "revision": 1, "starts_at": utc(recent_onset), "time_zone": ZONE.key,
    }, f"Recent main sleep confirmation did not update the expected boundary ({recent_after}).")
    print(f"partial-history/recent-night: confirmed 00:45 on Android; REST={recent_after}", flush=True)


def check_negative_scenarios(serial, demo, cases):
    port, _, credential, _ = demo.start_backend(wal_segment_size_mb=1)
    request = demo.request_for(port)
    token = sign_in(request, credential, expected_account="local-development")
    request("PUT", "/v1/nutrition/food-day-settings", 200,
            {"time_zone": ZONE.key, "bedtime": None}, token)
    warmup_date = datetime.now(ZONE).date() - timedelta(days=1)
    warmup_path = f"/v1/nutrition/food-day-boundaries/{warmup_date}"
    before_warmup = request("GET", warmup_path, 200, token=token)
    instrument(serial, port, credential, warmup_date, "probe-warmup")
    require(request("GET", warmup_path, 200, token=token) == before_warmup,
            "The no-access preflight changed the boundary.")
    print("Health Connect no-access screen and unchanged boundary verified before the first app grant.",
          flush=True)
    cutoff = grant_cutoff(serial)
    failures = []
    for case in cases:
        try:
            if case == "partial-history":
                check_partial_history(serial, port, credential, request, token, cutoff, warmup_date)
                continue

            date = cutoff[1].date() + timedelta(days=29)
            ground_truth = write_system_sleep(serial, date, "nap")
            target = "15:00"
            print(f"Nap fixture: verified provider insert ({ground_truth}), "
                  f"20 minutes at {date - timedelta(days=1)} {target} Moscow, within the app query.", flush=True)
            route = f"/v1/nutrition/food-day-boundaries/{date}"
            empty = request("GET", route, 200, token=token)
            require(empty["revision"] == 0 and empty["starts_at"] is None, "Expected a new boundary.")
            try:
                _, stored = report_probe(serial, port, credential, request, token, date, target,
                                         "nap/no-boundary", failures, retry_read_startup=True)
            except RuntimeError as error:
                message = f"nap/no-boundary: probe incomplete: {str(error).replace(credential, '[temporary demo key]')}"
                failures.append(message)
                print(message + "; continuing with the independent known-boundary case.", flush=True)
                stored = request("GET", route, 200, token=token)
            proven_onset = datetime.combine(date, time(2, 19), ZONE)
            request("PUT", route, 200, {
                "revision": stored["revision"], "starts_at": utc(proven_onset), "time_zone": ZONE.key,
            }, token)
            report_probe(serial, port, credential, request, token, date, target,
                         "nap/existing-boundary", failures, retry_read_startup=True)
        except Exception as error:
            report = str(error).replace(credential, "[temporary demo key]")
            failures.append(f"{case}: probe incomplete: {report}")
            print(f"{case}: probe incomplete: {report}", flush=True)
    if failures:
        raise RuntimeError("Android sleep acceptance: " + "; ".join(failures))
    print(f"{', '.join(cases)} preserved exact boundaries after reading and checking the confirmation action.", flush=True)


def smoke(serial, negative_cases=()):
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
            if negative_cases:
                if "partial-history" in negative_cases:
                    run_adb(serial, "shell", "pm", "grant", FIXTURE_PACKAGE, READ_SLEEP)
                check_negative_scenarios(serial, demo, negative_cases)
            else:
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
    parser.add_argument("--negative", action="store_true")
    parser.add_argument("--negative-case", choices=("nap", "partial-history"))
    args = parser.parse_args()
    if args.negative_case and not args.negative:
        parser.error("--negative-case requires --negative")
    cases = (args.negative_case,) if args.negative_case else ("nap", "partial-history")
    smoke(args.serial, negative_cases=cases if args.negative else ())
