#!/usr/bin/env python3
"""Read a fresh, local demo history through the Android emulator UI."""

import argparse
from pathlib import Path
import re
import subprocess
import sys
from time import monotonic, sleep
from xml.etree import ElementTree

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[3] / "scripts"))

from demo import DemoError, MEAL_ID, SNAPSHOT_PATH, demo_request, sign_in, verify_session_revoked


PACKAGE = "personal.lately.android.demo"
HIERARCHY = "/data/local/tmp/lately-android-demo.xml"
MEALS = {"Демо: йогурт", "Демо: яблоко", "Демо: творог"}


class Emulator:
    def __init__(self, serial):
        self.serial = serial

    def adb(self, *arguments):
        try:
            result = subprocess.run(["adb", "-s", self.serial, *arguments],
                                    capture_output=True, text=True, timeout=20)
        except (OSError, subprocess.TimeoutExpired):
            raise RuntimeError("ADB недоступен или не ответил вовремя.") from None
        if result.returncode:
            raise RuntimeError(f"ADB не выполнил команду {arguments[0]}.")
        return result.stdout

    def wait_for(self, *tags):
        deadline = monotonic() + 45
        while monotonic() < deadline:
            try:
                self.adb("shell", "rm", "-f", HIERARCHY)
                self.adb("shell", "uiautomator", "dump", HIERARCHY)
                xml = self.adb("exec-out", "cat", HIERARCHY)
                nodes = {
                    node.get("resource-id", "").split("/")[-1]: node
                    for node in ElementTree.fromstring(xml).iter("node")
                    if node.get("resource-id")
                }
                if all(tag in nodes for tag in tags):
                    return nodes
            except (RuntimeError, ElementTree.ParseError):
                # The accessibility tree briefly disappears during transitions.
                pass
            sleep(.4)
        raise RuntimeError("Интерфейс не показал ожидаемое состояние: " + ", ".join(tags))

    def tap(self, node):
        match = re.fullmatch(r"\[(\d+),(\d+)\]\[(\d+),(\d+)\]", node.get("bounds", ""))
        if match is None:
            raise RuntimeError("Не удалось определить границы элемента интерфейса.")
        left, top, right, bottom = map(int, match.groups())
        self.adb("shell", "input", "tap", str((left + right) // 2), str((top + bottom) // 2))

    def enter(self, node, value, previous_length=0):
        self.tap(node)
        if previous_length:
            self.adb("shell", "input", "keyevent", "123", *(["67"] * previous_length))
        self.adb("shell", "input", "text", value)

    def start(self):
        self.adb("shell", "am", "start", "-W", "-n", f"{PACKAGE}/app.history.android.MainActivity")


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


def smoke(emulator, port, credential):
    if emulator.adb("shell", "getprop", "ro.kernel.qemu").strip() != "1":
        raise RuntimeError("Нужен отдельный эмулятор Android.")
    rows, yogurt = demo_rows(port, credential)
    try:
        emulator.start()
        form = emulator.wait_for("server_address", "credential")
        address = f"http://10.0.2.2:{port}"
        previous = form["server_address"].get("text", "")
        if previous != address:
            emulator.enter(form["server_address"], address, len(previous))

        def submit(key):
            emulator.enter(emulator.wait_for("credential")["credential"], key)
            emulator.adb("shell", "input", "keyevent", "4")
            emulator.tap(emulator.wait_for("sign_in")["sign_in"])

        submit("invalid-test-credential")
        denied = emulator.wait_for("sign_in_message")["sign_in_message"].get("text", "")
        if "ключ" not in denied.lower():
            raise RuntimeError("Приложение не подтвердило отказ для неверного ключа.")
        submit(credential)

        def open_yogurt():
            nodes = emulator.wait_for(*sorted(rows))
            if {tag for tag in nodes if tag.startswith("meal_")} != rows:
                raise RuntimeError("Дневник Android должен показывать три записи демостенда.")
            emulator.tap(nodes[f"meal_{yogurt}"])
            portion = emulator.wait_for(f"detail_{yogurt}", "meal_portion")["meal_portion"].get("text", "")
            if " ".join(portion.split()) != "125 г":
                raise RuntimeError("В карточке Android ожидалась масса 125 г.")

        open_yogurt()
        emulator.adb("shell", "am", "force-stop", PACKAGE)
        emulator.start()
        open_yogurt()
        emulator.adb("shell", "input", "keyevent", "4")
        emulator.tap(emulator.wait_for("sign_out")["sign_out"])
        emulator.wait_for("server_address", "credential")
    finally:
        emulator.adb("shell", "rm", "-f", HIERARCHY)
    print("Android UI verified: 3 meals, 125 g, revision 2, session restored after restart.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--serial", default="emulator-5554")
    parser.add_argument("--api", required=True)
    parser.add_argument("--key-file", required=True, type=Path)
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
        smoke(Emulator(args.serial), int(match[1]), credential)
    except (DemoError, OSError, RuntimeError, UnicodeError) as error:
        print(error, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
