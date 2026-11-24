#!/usr/bin/env python3
"""Verify a fresh debug app on a disposable Android emulator."""

import argparse
import os
import re
import subprocess
import time
from urllib.parse import urlsplit
from urllib.request import Request, urlopen
from xml.etree import ElementTree


PACKAGE = "personal.lately.android"
ACTIVITY = f"{PACKAGE}/app.history.android.MainActivity"
HIERARCHY = "/data/local/tmp/lately-history-smoke.xml"
DEFAULT_ENDPOINT = "http://10.0.2.2:8080"
MEAL_ID = "635112af-c648-447b-8898-1a54b317eca9"
MEAL_REVISION = 2


class Emulator:
    def __init__(self, serial):
        self.serial = serial

    def adb(self, *arguments, timeout=20):
        return subprocess.check_output(
            ["adb", "-s", self.serial, *arguments],
            stderr=subprocess.STDOUT,
            text=True,
            timeout=timeout,
        )

    def hierarchy(self):
        self.adb("shell", "rm", "-f", HIERARCHY)
        self.adb("shell", "uiautomator", "dump", HIERARCHY)
        xml = self.adb("exec-out", "cat", HIERARCHY)
        return {
            node.get("resource-id", "").split("/")[-1]: node
            for node in ElementTree.fromstring(xml).iter("node")
            if node.get("resource-id")
        }

    def wait_for(self, *tags, text_contains=None):
        deadline = time.monotonic() + 40
        expected_text = text_contains or {}
        while time.monotonic() < deadline:
            try:
                nodes = self.hierarchy()
                tags_present = all(tag in nodes for tag in tags)
                text_present = all(tag in nodes and value in nodes[tag].get("text", "")
                                   for tag, value in expected_text.items())
                if tags_present and text_present:
                    return tuple(nodes[tag] for tag in tags)
            except (subprocess.CalledProcessError, subprocess.TimeoutExpired, ElementTree.ParseError):
                # Window transitions may briefly make UI Automator's hierarchy unavailable.
                pass
            time.sleep(0.4)
        raise RuntimeError(f"Timed out waiting for UI elements {tags}")

    def tap(self, node):
        match = re.fullmatch(r"\[(\d+),(\d+)\]\[(\d+),(\d+)\]", node.get("bounds", ""))
        if not match:
            raise RuntimeError(f"Missing bounds for {node.get('resource-id')}")
        left, top, right, bottom = map(int, match.groups())
        self.adb("shell", "input", "tap", str((left + right) // 2), str((top + bottom) // 2))

    def clear_and_type(self, node, value, previous_length=0):
        self.tap(node)
        if previous_length:
            self.adb("shell", "input", "keyevent", "123", *(["67"] * previous_length))
        self.adb("shell", "input", "text", value)

    def start(self):
        self.adb("shell", "am", "start", "-W", "-n", ACTIVITY)


def fixture_mode(fixture, mode):
    with urlopen(Request(f"{fixture}/test/{mode}", data=b"", method="POST"), timeout=5) as response:
        if response.status not in (200, 204):
            raise RuntimeError(f"Could not put the fixture in {mode} mode")


def smoke(emulator, fixture, port):
    row = f"meal_{MEAL_ID}_v{MEAL_REVISION}"
    detail = f"detail_{MEAL_ID}_v{MEAL_REVISION}"
    fixture_mode(fixture, "online")
    emulator.start()
    address, credential = emulator.wait_for("server_address", "credential")
    emulator.clear_and_type(address, f"http://10.0.2.2:{port}", len(DEFAULT_ENDPOINT))
    emulator.clear_and_type(credential, "mobile-smoke-key")
    emulator.adb("shell", "input", "keyevent", "4")
    emulator.tap(emulator.wait_for("sign_in")[0])
    emulator.tap(emulator.wait_for(row)[0])
    emulator.wait_for(detail)

    fixture_mode(fixture, "offline")
    try:
        emulator.adb("shell", "am", "force-stop", PACKAGE)
        emulator.start()
        item, _ = emulator.wait_for(
            row, "history_status", text_contains={"history_status": "Открыта сохранённая история"}
        )
        emulator.tap(item)
        emulator.wait_for(detail)
    finally:
        fixture_mode(fixture, "online")
    print(f"Android UI opened meal {MEAL_ID} revision {MEAL_REVISION} after an offline process restart.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--serial", default=os.environ.get("ANDROID_SERIAL", "emulator-5554"))
    parser.add_argument("--fixture", default="http://127.0.0.1:8765")
    args = parser.parse_args()
    if not re.fullmatch(r"emulator-\d+", args.serial):
        parser.error("use a disposable Android emulator; a physical device is not supported")
    fixture = urlsplit(args.fixture)
    if fixture.scheme != "http" or fixture.hostname != "127.0.0.1" or not fixture.port:
        parser.error("fixture must use a local HTTP loopback address and an explicit port")
    smoke(Emulator(args.serial), f"http://127.0.0.1:{fixture.port}", fixture.port)


if __name__ == "__main__":
    main()
