#!/usr/bin/env python3
"""Read a fresh, local demo history through the Android emulator UI."""

import argparse
import json
from pathlib import Path
import re
import subprocess
import sys
from types import SimpleNamespace
from urllib.parse import urlencode

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[3] / "scripts"))

from demo import Demo, DemoError, MEAL_ID, SNAPSHOT_PATH, demo_request, sign_in, verify_session_revoked
from diary_fixture import (
    CLARIFICATION_ENTRY, CLARIFICATION_TEXTS, ENTRY_TRANSCRIPTS, FIXTURE_RECORDS,
    TITLE_DAY, TITLE_WRITES, diary_relay, seed_diary, serve_demo_relay,
)
from habit_calendar_fixture import HabitMonthRelay, HabitYearRelay
from habit_compound_create_fixture import CompoundHabitCreationRelay
from habit_create_fixture import FIRST, SECOND, HabitCreationRelay
from habit_fixture import habit_relay, serve_habit_relay
from habit_goal_fixture import HabitGoalRelay
from wellbeing_fixture import WellbeingRelay


RUNNER = "personal.lately.android.demo.test/androidx.test.runner.AndroidJUnitRunner"
DEVICE_TESTS = {"app.history.android." + name for name in (
    "LiveDemoHistoryTest", "DevelopmentNetworkTest", "KeystoreSessionVaultTest",
)}
DIARY_TEST = "app.history.android.LiveDemoDiaryTest"
DIARY_TITLE_TEST = "app.history.android.LiveDemoDiaryTitleTest"
DIARY_ENTRY_TEST = "app.history.android.LiveDemoDiaryEntryTest"
DIARY_CLARIFICATION_TEST = "app.history.android.LiveDemoDiaryClarificationTest"
HABIT_WEEK_TEST = "app.history.android.LiveDemoHabitWeekTest"
WELLBEING_TEST = "app.history.android.LiveDemoWellbeingTest"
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


def require_emulator(serial):
    emulator = adb(serial, "shell", "getprop", "ro.kernel.qemu")
    if emulator.returncode or emulator.stdout.strip() != "1":
        raise RuntimeError("Нужен отдельный эмулятор Android.")


def smoke(serial, port, credential):
    require_emulator(serial)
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
        run_diary_test(serial, relay_port, relay, credential, DIARY_TEST, "diary")
    print("Android diary verified: day titles, details, pagination and sign-out before a delayed reply.")

    with diary_relay(port, scenario="title") as (relay_port, relay):
        run_diary_test(serial, relay_port, relay, credential, DIARY_TITLE_TEST, "diary_title")
        expected_writes = [(f"{TITLE_DAY}/title", title, 200, title) for title in TITLE_WRITES]
        if relay.title_writes != expected_writes or not relay.title_reply_truncated.is_set():
            raise RuntimeError("Ожидались три подтверждённых PUT, один с неполным ответом.")
        if not set(TITLE_WRITES[:2]) <= set(relay.titles_read):
            raise RuntimeError("Тест не перечитал подтверждённый и неопределённый заголовки.")

    token = sign_in(request, credential, expected_account="local-development")
    try:
        saved = request("GET", TITLE_DAY, 200, token=token)
        if saved.get("title") != TITLE_WRITES[-1]:
            raise RuntimeError("Go не вернул сохранённый заголовок после выхода.")
    finally:
        verify_session_revoked(request, token)
    print("Android diary rename verified: three stored titles, incomplete reply, reread and sign-out.")

    with diary_relay(port, scenario="clarification") as (relay_port, relay):
        try:
            run_diary_test(serial, relay_port, relay, credential, DIARY_CLARIFICATION_TEST, "diary_clarification")
            verify_clarification_writes(relay)
        finally:
            print("Clarification relay: PUT statuses", [code for _, _, code, _ in relay.clarification_writes],
                  "dropped replies", relay.clarification_replies_dropped,
                  "GET statuses", [code for _, code in relay.clarification_reads])
    verify_saved_entries(request, credential, {}, CLARIFICATION_TEXTS)
    print("Android diary clarification verified: exact replay, read-only recovery, back and sign-out.")

    with diary_relay(port, scenario="entry") as (relay_port, relay):
        run_diary_test(serial, relay_port, relay, credential, DIARY_ENTRY_TEST, "diary_entry")
        entries = verify_entry_writes(relay)
    verify_saved_entries(request, credential, entries, CLARIFICATION_TEXTS)
    print("Android diary write verified: three stored notes, identical retry and sign-out before the last reply.")


def verify_clarification_writes(relay):
    writes = relay.clarification_writes
    first, retry, back, logout = CLARIFICATION_TEXTS
    dropped = relay.clarification_replies_dropped
    expected = [(201, first), (201, retry)] + [(204, retry)] * dropped + [(201, back), (201, logout)]
    if not dropped or not relay.clarification_retry_allowed.is_set() or [
        (code, event) for _, _, code, event in writes
    ] != expected:
        raise RuntimeError("Ожидались четыре уточнения и один точный повтор после потери ответа.")
    if any(write[:2] != writes[1][:2] for write in writes[2:-2]):
        raise RuntimeError("Повтор уточнения изменил путь или тело запроса.")
    command_ids = set()
    for path, body, _, event in writes:
        command_id = path.rsplit("/", 1)[-1]
        if (path != f"{TITLE_DAY}/entries/{CLARIFICATION_ENTRY}/clarifications/{command_id}"
                or not MEAL_ID.fullmatch(command_id) or json.loads(body or b"{}") != {"event": event}):
            raise RuntimeError("Уточнение сохранилось для неожиданного дня или записи.")
        command_ids.add(command_id)
    if len(command_ids) != len(CLARIFICATION_TEXTS) or relay.clarification_replies_released != 2:
        raise RuntimeError("Не подтверждены уникальные уточнения и оба задержанных ответа.")
    reads = relay.clarification_reads
    failures = [index for index, (_, status) in enumerate(reads) if status == 500]
    if len(failures) != 1:
        raise RuntimeError("Ожидалась одна ошибка чтения после сохранения.")
    failure = failures[0]
    expected_cursor = {"limit": ["2"], "after": ["30000000-0000-4000-8000-000000000002"]}
    if reads[failure:failure + 2] != [(expected_cursor, 500), (expected_cursor, 200)]:
        raise RuntimeError("Кнопка перечитывания не восстановила нужную страницу.")


def verify_entry_writes(relay):
    writes = relay.entry_writes
    expected_order = (ENTRY_TRANSCRIPTS[0], ENTRY_TRANSCRIPTS[1], ENTRY_TRANSCRIPTS[1], ENTRY_TRANSCRIPTS[2])
    if [write[2] for write in writes] != [201, 201, 200, 201] or not relay.entry_reply_truncated.is_set():
        raise RuntimeError("Ожидались три новые записи и один успешный повтор после неполного ответа.")
    if (writes[1][0], writes[1][1]) != (writes[2][0], writes[2][1]):
        raise RuntimeError("Повтор дневника поменял UUID или тело запроса.")
    entries = {}
    for (path, body, _, accepted), transcript in zip(writes, expected_order):
        entry_id = path.rsplit("/", 1)[-1]
        if (path != f"{TITLE_DAY}/entries/{entry_id}" or not MEAL_ID.fullmatch(entry_id)
                or json.loads(body or b"{}") != {"transcript": transcript, "events": []}
                or accepted != {"id": entry_id, "transcript": transcript, "events": []}):
            raise RuntimeError("Сервер подтвердил неожиданный текст, день, UUID или события.")
        entries[entry_id] = accepted
    if len(entries) != len(ENTRY_TRANSCRIPTS):
        raise RuntimeError("Новые записи должны иметь разные UUID.")
    return entries


def verify_saved_entries(request, credential, expected_entries, clarifications):
    day = TITLE_DAY.rsplit("/", 1)[-1]
    original_entries = {
        f"30000000-0000-4000-8000-{number:012d}": {"transcript": transcript, "events": events}
        for number, (date, transcript, events) in enumerate(FIXTURE_RECORDS, start=1) if date == day
    }
    original_entries = {entry_id: {**entry, "id": entry_id} for entry_id, entry in original_entries.items()}
    original_entries[CLARIFICATION_ENTRY]["events"] = original_entries[CLARIFICATION_ENTRY]["events"] + list(clarifications)
    wanted = {**original_entries, **expected_entries}
    token = sign_in(request, credential, expected_account="local-development")
    try:
        saved = {}
        query = {"limit": 2}
        for _ in range(len(wanted)):
            page = request("GET", f"{TITLE_DAY}?{urlencode(query)}", 200, token=token)
            if page.get("title") != TITLE_WRITES[-1]:
                raise RuntimeError("Запись или уточнение изменили заголовок дня.")
            for record in page["entries"]:
                if record["id"] in saved:
                    raise RuntimeError("Повторная страница вернула дубликат записи.")
                saved[record["id"]] = record
            cursor = page.get("next_after")
            if cursor is None:
                break
            query["after"] = cursor
        if saved != wanted or cursor is not None:
            raise RuntimeError("Записи и события выбранного дня не совпали с ожидаемыми.")
    finally:
        verify_session_revoked(request, token)


def run_diary_test(serial, relay_port, relay, credential, test_class, argument_prefix):
    result = adb(serial, "shell", "am", "instrument", "-w", "-r",
                 "-e", "class", test_class,
                 "-e", f"{argument_prefix}_origin", f"http://10.0.2.2:{relay_port}",
                 "-e", f"{argument_prefix}_credential", credential, RUNNER, timeout=180)
    verify_instrumentation(serial, result, credential, {test_class}, "Compose-тест дневника не прошёл.")
    if not (relay.waiting.is_set() and relay.released_by_test.is_set() and relay.completed.is_set()):
        raise RuntimeError("Тест не отпустил задержанный ответ после выхода.")


def smoke_habit_creation(serial):
    demo = Demo(SimpleNamespace(requested=False))
    try:
        port, _, credential, _ = demo.start_backend(wal_segment_size_mb=1)
        request = demo.request_for(port)
        relay = HabitCreationRelay(port, request, credential)
        with serve_habit_relay(relay) as relay_port:
            try:
                run_habit_test(serial, relay_port, credential, "createsSimpleHabitAndKeepsTheSameRequest")
                relay.verify()
            finally:
                print("Habit create relay: PUT statuses", [status for _, _, status in relay.creates],
                      "dropped replies", relay.drop_count, "week reads", len(relay.reads) - 1,
                      "sign-out statuses", relay.sign_outs)
        print("Android habit creation verified: exact replay, one saved habit, first mark and delayed reply after sign-out.")

        prior = ((relay.first_id, FIRST, "simple"), (relay.hold.habit, SECOND, "simple"))
        compound = CompoundHabitCreationRelay(port, request, credential, prior)
        with serve_habit_relay(compound) as relay_port:
            try:
                run_habit_test(serial, relay_port, credential, "createsCompoundHabitAndMarksOnePart")
                compound.verify()
            finally:
                print("Compound habit create relay: PUT statuses", [status for _, _, status in compound.creates],
                      "dropped replies", compound.drop_count, "part mark statuses",
                      [status for _, _, status in compound.marks])
        print("Android compound habit creation verified: duplicate rejected, exact replay, ordered parts and one mark.")
    finally:
        if not demo.close():
            raise RuntimeError("Не удалось остановить стенд создания привычек.")


def smoke_habits(serial, port, credential):
    smoke_habit_calendar(serial, HabitYearRelay, "readsHabitYearAndDrillsDownToWeek", "year")
    smoke_habit_calendar(serial, HabitMonthRelay, "readsHabitMonthAndReturnsToCurrentWeek", "month")
    # Both creation tests share their own temporary database and leave a signed-out app.
    smoke_habit_creation(serial)
    smoke_habit_goal(serial)

    def request(method, path, status, payload=None, token=None):
        return demo_request(port, method, path, status, payload, token, None)

    with habit_relay(port, request, credential) as (relay_port, relay):
        try:
            run_habit_test(serial, relay_port, credential, "readsTwoWeeksAndDiscardsResponsesAfterLeaving")
            relay.verify()
            part_ids = relay.seeded_part_ids
        finally:
            print("Habit relay: list page sizes", [size for _, size in relay.list_reads],
                  "history statuses", [status for _, _, status in relay.history_reads],
                  "released replies", len(relay.released))
    print("Android habit week verified: empty list, pagination, seven dates per habit, back and sign-out.")

    with habit_relay(port, request, credential, mark=True) as (relay_port, relay):
        try:
            run_habit_test(serial, relay_port, credential, "marksSimpleHabitAndRetriesTheSameCompletion")
            relay.verify_marks()
        finally:
            print("Habit mark relay: PUT statuses", [status for _, _, status in relay.mark_writes],
                  "dropped replies", relay.mark_replies_dropped,
                  "GET statuses", [status for _, _, status in relay.history_reads],
                  "released replies", len(relay.released))
    print("Android habit mark verified: three distinct marks, exact retry, read-only recovery and sign-out.")

    with habit_relay(port, request, credential, part_ids=part_ids) as (relay_port, relay):
        try:
            run_habit_test(serial, relay_port, credential, "marksHabitPartsAndRefreshesTheWeekAfterClosing")
            relay.verify_part_marks()
        finally:
            print("Habit part relay: PUT statuses", [status for _, _, status in relay.mark_writes],
                  "dropped replies", relay.mark_replies_dropped,
                  "reading sequence", [(path.rsplit("/", 1)[-1], status) for path, _, status in relay.part_reads],
                  "released replies", len(relay.released))
    print("Android habit parts verified: two distinct parts, exact retry, read-only recovery and close.")


def smoke_habit_calendar(serial, relay_type, method, scale):
    demo = Demo(SimpleNamespace(requested=False))
    try:
        port, _, credential, _ = demo.start_backend(wal_segment_size_mb=1)
        relay = relay_type(port, demo.request_for(port), credential)
        relay.seed()
        with serve_habit_relay(relay) as relay_port:
            try:
                run_habit_test(serial, relay_port, credential, method)
                relay.verify()
            finally:
                print(f"Habit {scale} relay: reads", relay.reads, "habit writes", len(relay.writes))
        print(f"Android habit {scale} verified: calendar boundaries, full weeks, one-tap return and delayed response.")
    finally:
        if not demo.close():
            raise RuntimeError("Не удалось остановить стенд проверки календаря привычки.")


def smoke_habit_goal(serial):
    require_emulator(serial)
    demo = Demo(SimpleNamespace(requested=False))
    try:
        port, _, credential, _ = demo.start_backend(wal_segment_size_mb=1)
        relay = HabitGoalRelay(port, demo.request_for(port), credential)
        relay.seed()
        with serve_habit_relay(relay) as relay_port:
            try:
                run_habit_test(serial, relay_port, credential, "changesHabitGoalAndChecksLostReply")
                relay.verify()
            except RuntimeError:
                print(f"Goal requests (date, content length present, chunked): {relay.goal_requests!r}", file=sys.stderr)
                print(f"Goal writes and responses: {relay.goal_writes!r}", file=sys.stderr)
                print(f"Habit calendar reads and responses: {relay.history_reads!r}", file=sys.stderr)
                transport = adb(serial, "logcat", "-d", "-s", "LatelyHabitGoal:D")
                if transport.returncode == 0 and transport.stdout.strip():
                    print(transport.stdout.replace(credential, "[temporary demo key]"), file=sys.stderr)
                raise
        print("Android habit goal verified: dated changes, original marks, read-only recovery and sign-out.")
    finally:
        if not demo.close():
            raise RuntimeError("Не удалось остановить стенд проверки цели привычки.")


def run_habit_test(serial, relay_port, credential, method):
    result = adb(serial, "shell", "am", "instrument", "-w", "-r", "-e", "class", f"{HABIT_WEEK_TEST}#{method}",
                 "-e", "habit_origin", f"http://10.0.2.2:{relay_port}", "-e", "habit_credential", credential,
                 RUNNER, timeout=180)
    verify_instrumentation(serial, result, credential, {HABIT_WEEK_TEST}, "Compose-тест привычек не прошёл.")


def smoke_wellbeing(serial):
    require_emulator(serial)
    demo = Demo(SimpleNamespace(requested=False))
    try:
        port, _, credential, _ = demo.start_backend(wal_segment_size_mb=1)
        relay = WellbeingRelay(port, demo, credential)
        with serve_demo_relay(relay.handle, relay.release.set) as relay_port:
            result = adb(serial, "shell", "am", "instrument", "-w", "-r", "-e", "class", WELLBEING_TEST,
                         "-e", "wellbeing_origin", f"http://10.0.2.2:{relay_port}",
                         "-e", "wellbeing_credential", credential, RUNNER, timeout=180)
            verify_instrumentation(serial, result, credential, {WELLBEING_TEST}, "Compose-тест самочувствия не прошёл.")
            relay.verify()
        print("Android wellbeing verified: truncated 201, exact replay 200, second 201, two PostgreSQL rows.")
    finally:
        if not demo.close():
            raise RuntimeError("Не удалось остановить стенд самочувствия.")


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
    parser.add_argument("--api")
    parser.add_argument("--key-file", type=Path)
    parser.add_argument("--with-diary", action="store_true")
    parser.add_argument("--with-habits", action="store_true")
    parser.add_argument("--with-wellbeing", action="store_true")
    separate = parser.add_mutually_exclusive_group()
    separate.add_argument("--only-wellbeing", action="store_true")
    separate.add_argument("--only-habit-goal", action="store_true")
    args = parser.parse_args()
    if not re.fullmatch(r"emulator-\d+", args.serial):
        parser.error("Укажите серию отдельного эмулятора.")
    if args.only_wellbeing or args.only_habit_goal:
        if args.api or args.key_file or args.with_diary or args.with_habits or args.with_wellbeing:
            parser.error("Отдельная проверка запускает свой демостенд.")
        try:
            if args.only_habit_goal:
                smoke_habit_goal(args.serial)
            else:
                smoke_wellbeing(args.serial)
        except (DemoError, OSError, RuntimeError, UnicodeError) as error:
            print(error, file=sys.stderr)
            return 1
        return 0
    match = re.fullmatch(r"http://127\.0\.0\.1:([1-9][0-9]{0,4})", args.api or "")
    if match is None or int(match[1]) > 65535 or args.key_file is None:
        parser.error("Укажите локальный адрес API демостенда и файл временного ключа.")
    path = args.key_file.resolve()
    if path.name != "token" or not path.parent.name.startswith("lately-demo-") or path.parent.parent != Path("/tmp").resolve():
        parser.error("Укажите временный файл ключа, созданный демостендом.")
    try:
        credential = path.read_text(encoding="ascii").strip()
        if not re.fullmatch(r"[A-Za-z0-9_-]{43}", credential):
            raise RuntimeError("Нужен сгенерированный ключ демостенда.")
        port = int(match[1])
        smoke(args.serial, port, credential)
        if args.with_wellbeing:
            smoke_wellbeing(args.serial)
        if args.with_diary:
            smoke_diary(args.serial, port, credential)
        if args.with_habits:
            smoke_habits(args.serial, port, credential)
    except (DemoError, OSError, RuntimeError, UnicodeError) as error:
        print(error, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
