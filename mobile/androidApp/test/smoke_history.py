#!/usr/bin/env python3
"""Read a fresh, local demo history through the Android emulator UI."""

import argparse
from pathlib import Path
import re
import subprocess
import sys

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[3] / "scripts"))

from demo import DemoError, MEAL_ID, SNAPSHOT_PATH, demo_request, sign_in, verify_session_revoked
from diary_fixture import diary_relay, seed_diary


RUNNER = "personal.lately.android.demo.test/androidx.test.runner.AndroidJUnitRunner"
DEVICE_TESTS = {"app.history.android." + name for name in (
    "LiveDemoHistoryTest", "DevelopmentNetworkTest", "KeystoreSessionVaultTest",
)}
DIARY_TEST = "app.history.android.LiveDemoDiaryTest"
MEALS = {"Демо: йогурт", "Демо: яблоко", "Демо: творог"}


def demo_rows(port, credential):
    def request(method, path, status, payload=None, token=None):
        return demo_request(port, method, path, status, payload, token, None)

    token = sign_in(request, credential, expected_account="local-development")
    try:
        snapshot = request("GET", SNAPSHOT_PATH, 200, token=token)
    finally:
        verify_session_revoked(request, token)
    rows = snapshot["meals"]
    if snapshot["cursor"] != "4" or len(rows) != 3 or {row["name"] for row in rows} != MEALS:
        raise RuntimeError("Для проверки нужен свежий демостенд с тремя приёмами.")
    if not all(MEAL_ID.fullmatch(row["id"]) and type(row["revision"]) is int for row in rows):
        raise RuntimeError("Ответ демостенда содержит неверную ссылку на приём.")
    yogurt = next(row for row in rows if row["name"] == "Демо: йогурт")
    if yogurt["grams"] != 125 or yogurt["revision"] != 2:
        raise RuntimeError("Демоистория не содержит йогурт 125 г на ревизии 2.")
    return {f"meal_{row['id']}_v{row['revision']}" for row in rows}, f"{yogurt['id']}_v{yogurt['revision']}"


def adb(serial, *arguments, timeout=20):
    try:
        return subprocess.run(["adb", "-s", serial, *arguments], capture_output=True, text=True, timeout=timeout)
    except (OSError, subprocess.TimeoutExpired):
        raise RuntimeError("ADB недоступен или не ответил вовремя.") from None


def smoke(serial, port, credential):
    emulator = adb(serial, "shell", "getprop", "ro.kernel.qemu")
    if emulator.returncode or emulator.stdout.strip() != "1":
        raise RuntimeError("Нужен отдельный эмулятор Android.")
    rows, yogurt = demo_rows(port, credential)
    result = adb(serial, "shell", "am", "instrument", "-w", "-r",
                 "-e", "demo_origin", f"http://10.0.2.2:{port}",
                 "-e", "demo_credential", credential,
                 "-e", "demo_meals", ",".join(sorted(rows)),
                 "-e", "demo_yogurt", yogurt, RUNNER, timeout=180)
    verify_instrumentation(serial, result, credential, DEVICE_TESTS,
                           "Compose-тест истории или проверка Android-хранилища не прошли.")
    print("Android UI verified: 3 meals, 125 g, revision 2. Device tests passed.")


def smoke_diary(serial, port, credential):
    def request(method, path, status, payload=None, token=None):
        return demo_request(port, method, path, status, payload, token, None)

    seed_diary(request, credential)
    with diary_relay(port) as (relay_port, relay):
        result = adb(serial, "shell", "am", "instrument", "-w", "-r",
                     "-e", "class", DIARY_TEST,
                     "-e", "diary_origin", f"http://10.0.2.2:{relay_port}",
                     "-e", "diary_credential", credential, RUNNER, timeout=180)
        verify_instrumentation(serial, result, credential, {DIARY_TEST},
                               "Compose-тест дневника не прошёл.")
        if not (relay.waiting.is_set() and relay.released_by_test.is_set() and relay.completed.is_set()):
            raise RuntimeError("Тест не отпустил задержанный ответ после выхода.")
    print("Android diary verified: day titles, details, pagination and sign-out before a delayed reply.")


def verify_instrumentation(serial, result, credential, expected_classes, error_message):
    output = result.stdout.replace(credential, "[temporary demo key]")
    errors = result.stderr.replace(credential, "[temporary demo key]")
    parts = re.split(r"(?m)^INSTRUMENTATION_STATUS_CODE: (-?[0-9]+)$", output)
    passed = {name for block, status in zip(parts[::2], parts[1::2]) if status == "0"
              for name in re.findall(r"(?m)^INSTRUMENTATION_STATUS: class=(.+)$", block)}
    if result.returncode or not expected_classes <= passed or not re.search(r"(?m)^OK \([0-9]+ tests?\)$", output):
        print(output, file=sys.stderr)
        print(errors, file=sys.stderr)
        crash = adb(serial, "logcat", "-d", "-b", "crash", "-t", "120")
        if crash.returncode == 0 and crash.stdout.strip():
            print(crash.stdout.replace(credential, "[temporary demo key]"), file=sys.stderr)
        raise RuntimeError(error_message)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--serial", default="emulator-5554")
    parser.add_argument("--api", required=True)
    parser.add_argument("--key-file", required=True, type=Path)
    parser.add_argument("--with-diary", action="store_true")
    args = parser.parse_args()
    match = re.fullmatch(r"http://127\.0\.0\.1:([1-9][0-9]{0,4})", args.api)
    if match is None or int(match[1]) > 65535 or not re.fullmatch(r"emulator-\d+", args.serial):
        parser.error("Укажите локальный адрес API демостенда и серию эмулятора.")
    path = args.key_file.resolve()
    if path.name != "token" or not path.parent.name.startswith("lately-demo-") or path.parent.parent != Path("/tmp").resolve():
        parser.error("Укажите временный файл ключа, созданный демостендом.")
    try:
        credential = path.read_text(encoding="ascii").strip()
        if not re.fullmatch(r"[A-Za-z0-9_-]{43}", credential):
            raise RuntimeError("Нужен сгенерированный ключ демостенда.")
        port = int(match[1])
        smoke(args.serial, port, credential)
        if args.with_diary:
            smoke_diary(args.serial, port, credential)
    except (DemoError, OSError, RuntimeError, UnicodeError) as error:
        print(error, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
