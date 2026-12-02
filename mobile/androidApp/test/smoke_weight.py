#!/usr/bin/env python3
"""Verify the real Health Connect weight flow on a disposable Android 35+ emulator."""

import argparse
import os
from pathlib import Path
import subprocess
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import zipfile

from smoke_history import Demo, RUNNER, adb, require_emulator, verify_instrumentation


FIXTURE_PACKAGE = "test.lately.weightfixture"
DEMO_PACKAGE = "personal.lately.android.demo"
TEST_CLASS = "app.history.android.LiveDemoWeightTest"
READ_WEIGHT = "android.permission.health.READ_WEIGHT"
WRITE_WEIGHT = "android.permission.health.WRITE_WEIGHT"


def build_fixture(directory, fixture="weight"):
    source = Path(__file__).with_name(f"{fixture}-fixture")
    activity = f"{fixture.capitalize()}FixtureActivity.java"
    sdk = Path(os.environ["ANDROID_HOME"])
    tools = sdk / "build-tools/36.0.0"
    platform = sdk / "platforms/android-37.0/android.jar"
    classes = directory / "classes"
    classes.mkdir()
    subprocess.run(["javac", "--release", "17", "-classpath", platform,
                    "-d", classes, source / activity], check=True)
    subprocess.run([tools / "d8", "--lib", platform, "--min-api", "34", "--output", directory,
                    *classes.rglob("*.class")], check=True)
    unsigned = directory / "fixture-unsigned.apk"
    subprocess.run([tools / "aapt2", "link", "-I", platform, "--manifest", source / "AndroidManifest.xml",
                    "-o", unsigned], check=True)
    with zipfile.ZipFile(unsigned, "a") as apk:
        apk.write(directory / "classes.dex", "classes.dex")
    aligned = directory / "fixture-aligned.apk"
    subprocess.run([tools / "zipalign", "4", unsigned, aligned], check=True)
    key = directory / "fixture.p12"
    subprocess.run(["keytool", "-genkeypair", "-noprompt", "-keystore", key, "-storepass", "android",
                    "-alias", f"{fixture}-fixture", "-keyalg", "RSA", "-keysize", "2048",
                    "-dname", f"CN={fixture.capitalize()} Fixture", "-validity", "1"], check=True)
    signed = directory / "fixture.apk"
    subprocess.run([tools / "apksigner", "sign", "--ks", key,
                    "--ks-pass", "pass:android", "--out", signed, aligned], check=True)
    return signed


def run_adb(serial, *args):
    result = adb(serial, *args)
    if result.returncode:
        raise RuntimeError(f"ADB failed: {result.stderr.strip() or result.stdout.strip()}")
    return result.stdout.strip()


def smoke(serial):
    require_emulator(serial)
    if int(run_adb(serial, "shell", "getprop", "ro.build.version.sdk")) < 34:
        raise RuntimeError("The test fixture needs the system Health Connect provider.")
    with TemporaryDirectory(prefix="lately-weight-fixture-") as work:
        install_fixture = build_fixture(Path(work))
        demo = Demo(SimpleNamespace(requested=False))
        installed = False
        try:
            run_adb(serial, "install", str(install_fixture))
            installed = True
            run_adb(serial, "shell", "pm", "grant", FIXTURE_PACKAGE, WRITE_WEIGHT)
            port, _, credential, _ = demo.start_backend(wal_segment_size_mb=1)

            def instrument(method):
                result = adb(serial, "shell", "am", "instrument", "-w", "-r",
                             "-e", "class", f"{TEST_CLASS}#{method}",
                             "-e", "weight_origin", f"http://10.0.2.2:{port}",
                             "-e", "weight_credential", credential, RUNNER, timeout=160)
                verify_instrumentation(serial, result, credential, {TEST_CLASS}, f"Health Connect failed: {method}")
                print(f"Android UI verified: {method}", flush=True)

            dialog_failure = None
            try:
                instrument("requestsWeightPermission")
            except RuntimeError as error:
                dialog_failure = error
                # Keep checking the real provider when a system dialog assertion fails.
                run_adb(serial, "shell", "pm", "grant", DEMO_PACKAGE, READ_WEIGHT)
            instrument("readsHealthConnectWeightAndRefreshes")
            run_adb(serial, "shell", "pm", "revoke", DEMO_PACKAGE, READ_WEIGHT)
            instrument("hidesWeightAfterPermissionRevocation")
            if dialog_failure is not None:
                raise dialog_failure
        finally:
            try:
                if installed:
                    run_adb(serial, "uninstall", FIXTURE_PACKAGE)
            finally:
                if not demo.close():
                    raise RuntimeError("The temporary demo did not shut down.")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--serial", default="emulator-5554")
    smoke(parser.parse_args().serial)
