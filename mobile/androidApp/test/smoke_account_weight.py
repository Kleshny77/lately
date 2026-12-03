#!/usr/bin/env python3
"""Verify account weight and sign-out on a disposable Android emulator."""

import argparse
from contextlib import ExitStack, contextmanager, redirect_stderr
from datetime import datetime
import io
import sys
from types import SimpleNamespace

from smoke_history import Demo, RUNNER, adb, require_emulator, sign_in, verify_instrumentation


TEST_CLASS = "app.history.android.LiveDemoWeightTest"
TEST_METHOD = "readsAccountWeightAndClearsOnAccountSwitch"
WEIGHT_PATH = "/v1/health/weight"
SOURCE_ID = "4862b702-5cf3-4f66-87dd-19bd697c15b1"
OLDER = {
    "id": "a243a747-2394-46da-a04f-e49c4341975f",
    "measured_at": "2026-02-12T06:42:00Z",
    "kilograms": 99.87,
}
LATEST = {
    "id": "d642b758-8278-44cb-9099-c3e151e11472",
    "measured_at": "2026-02-13T21:26:00Z",
    "kilograms": 73.4645,
}


def seed_and_check_weight(request, credential):
    token = sign_in(request, credential, expected_account="local-development")
    try:
        state = request("PUT", "/v1/health/weight-sync", 200, {
            "enabled": True, "source_id": SOURCE_ID, "base_revision": 0,
        }, token=token)
        request("PUT", WEIGHT_PATH, 200, {
            "source_id": SOURCE_ID, "base_revision": state["revision"],
            "upserts": [OLDER, LATEST], "deletes": [],
        }, token=token)
        snapshot = request("GET", f"{WEIGHT_PATH}?limit=1", 200, token=token)
        latest = snapshot["latest"]
        if (latest["id"] != LATEST["id"] or latest["kilograms"] != LATEST["kilograms"]
                or datetime.fromisoformat(latest["measured_at"]) != datetime.fromisoformat(LATEST["measured_at"])
                or snapshot["measurements"] != [latest] or not snapshot["has_more"]):
            raise RuntimeError("Go не вернул ожидаемый последний замер из двух.")
    finally:
        request("DELETE", "/v1/auth/session", 204, token=token)


def check_empty_weight(request, credential):
    token = sign_in(request, credential, expected_account="local-development")
    try:
        snapshot = request("GET", f"{WEIGHT_PATH}?limit=1", 200, token=token)
        if snapshot["latest"] is not None or snapshot["measurements"]:
            raise RuntimeError("У второго тестового аккаунта не должно быть замеров.")
    finally:
        request("DELETE", "/v1/auth/session", 204, token=token)


def close_demo(demo):
    if not demo.close():
        raise RuntimeError("Не удалось подтвердить остановку временного демостенда.")


@contextmanager
def account_weight_demos():
    stop = SimpleNamespace(requested=False)
    with ExitStack() as cleanup:
        populated = Demo(stop)
        cleanup.callback(close_demo, populated)
        port, _, credential, _ = populated.start_backend(wal_segment_size_mb=1)
        seed_and_check_weight(populated.request_for(port), credential)

        empty = Demo(stop)
        cleanup.callback(close_demo, empty)
        empty_port, _, empty_credential, _ = empty.start_backend(wal_segment_size_mb=1)
        check_empty_weight(empty.request_for(empty_port), empty_credential)
        yield port, credential, empty_port, empty_credential


def smoke(serial):
    require_emulator(serial)
    with account_weight_demos() as (port, credential, empty_port, empty_credential):
        result = adb(serial, "shell", "am", "instrument", "-w", "-r",
                     "-e", "class", f"{TEST_CLASS}#{TEST_METHOD}",
                     "-e", "account_weight_origin", f"http://10.0.2.2:{port}",
                     "-e", "account_weight_credential", credential,
                     "-e", "account_weight_empty_origin", f"http://10.0.2.2:{empty_port}",
                     "-e", "account_weight_empty_credential", empty_credential, RUNNER, timeout=180)
        diagnostics = io.StringIO()
        try:
            with redirect_stderr(diagnostics):
                verify_instrumentation(serial, result, credential, {TEST_CLASS},
                                       "Compose-тест веса аккаунта не прошёл.")
        finally:
            print(diagnostics.getvalue().replace(empty_credential, "[temporary demo key]"),
                  file=sys.stderr, end="")
    print("Android account weight verified: latest of two, date, sign-out and empty account.")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--serial", default="emulator-5554")
    smoke(parser.parse_args().serial)
