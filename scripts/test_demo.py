"""Exercise the demo check through synthetic HTTP responses and a fake stand."""

from contextlib import redirect_stderr, redirect_stdout
from io import StringIO
import json
from pathlib import Path
import subprocess
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, Mock, call, patch

import demo


TODAY = "2026-11-29"
YESTERDAY = "2026-11-28"
YOGURT = "12345678-1234-4abc-8def-123456789abc"
SNAPSHOT = "/v1/sync/snapshot"
HISTORY = f"/v1/meals/{YOGURT}/revisions"
SUMMARY_TODAY = f"/v1/nutrition/days/{TODAY}"
SUMMARY_YESTERDAY = f"/v1/nutrition/days/{YESTERDAY}"
REPORT = {"status": "ok", "meal_count": 3, "history_revision_count": 2, "day_count": 2}
WEB_REPORT = {**REPORT, "web_verified": True}


def responses():
    yogurt = {
        "id": YOGURT, "name": "Демо: йогурт", "date": TODAY, "grams": 125,
        "protein_mg_per_100g": 12000, "protein_mg": 15000, "revision": 2,
    }
    apple = {
        "id": "22345678-1234-4abc-8def-123456789abc", "name": "Демо: яблоко", "date": YESTERDAY, "grams": 180,
        "protein_mg_per_100g": None, "protein_mg": None, "revision": 1,
    }
    cottage_cheese = {
        "id": "32345678-1234-4abc-8def-123456789abc", "name": "Демо: творог", "date": YESTERDAY, "grams": 100,
        "protein_mg_per_100g": 17000, "protein_mg": 17000, "revision": 1,
    }
    return {
        ("POST", "/v1/auth/sessions", 201): {"account_id": "local-development", "access_token": "new-session"},
        ("GET", SNAPSHOT, 200): {"cursor": "4", "meals": [apple, cottage_cheese, yogurt]},
        ("GET", HISTORY, 200): [{**yogurt, "grams": 150, "revision": 1, "protein_mg": 18000}, dict(yogurt)],
        ("GET", SUMMARY_TODAY, 200): {
            "date": TODAY, "meal_count": 1, "meals_with_protein": 1, "known_protein_mg": 15000,
            "total_protein_mg": {"min": 15000, "max": 15000},
        },
        ("GET", SUMMARY_YESTERDAY, 200): {
            "date": YESTERDAY, "meal_count": 2, "meals_with_protein": 1, "known_protein_mg": 17000,
            "total_protein_mg": {"min": 17000, "max": 17000},
        },
        ("DELETE", "/v1/auth/session", 204): None,
        ("GET", SNAPSHOT, 401): {"code": "unauthorized"},
    }


def fake_request(replies):
    return Mock(side_effect=lambda method, path, status, *args, **kwargs: replies[(method, path, status)])


def web_replies():
    initial = responses()[("GET", SNAPSHOT, 200)]
    corrected = {**initial["meals"][2], "grams": 110, "revision": 3, "protein_mg": 13200}
    updated = {"cursor": "5", "meals": [*initial["meals"][:2], dict(corrected)]}
    return [
        {"account_id": "local-development", "access_token": "web-session"},
        initial, corrected, updated, None, {"code": "unauthorized"},
    ]


class VerifyDemoTests(unittest.TestCase):
    def test_reads_seed_dates_and_revisions_then_rejects_the_revoked_token(self):
        request = fake_request(responses())
        self.assertEqual(demo.verify_demo(request, "fixture-key", TODAY, YESTERDAY), REPORT)
        self.assertEqual(request.call_args_list, [
            call("POST", "/v1/auth/sessions", 201, {"credential": "fixture-key"}),
            call("GET", SNAPSHOT, 200, token="new-session"),
            call("GET", HISTORY, 200, token="new-session", response_type=list),
            call("GET", SUMMARY_TODAY, 200, token="new-session"),
            call("GET", SUMMARY_YESTERDAY, 200, token="new-session"),
            call("DELETE", "/v1/auth/session", 204, token="new-session"),
            call("GET", SNAPSHOT, 401, token="new-session"),
        ])

    def test_rejects_missing_numbers_ambiguous_types_and_wrong_day_totals(self):
        for alter in (
            lambda replies: replies[("GET", SNAPSHOT, 200)]["meals"][0].pop("protein_mg"),
            lambda replies: replies[("GET", SNAPSHOT, 200)]["meals"][0].update(protein_mg=0),
            lambda replies: replies[("GET", SNAPSHOT, 200)]["meals"][2].update(grams=125.0),
            lambda replies: replies[("GET", SUMMARY_TODAY, 200)].update(meal_count=True),
            lambda replies: replies[("GET", SUMMARY_YESTERDAY, 200)].update(known_protein_mg=15000),
            lambda replies: replies[("GET", SUMMARY_YESTERDAY, 200)]["total_protein_mg"].update(max=17001),
            lambda replies: replies[("GET", SUMMARY_TODAY, 200)].pop("total_protein_mg"),
        ):
            replies = responses()
            alter(replies)
            with self.assertRaises(demo.DemoError):
                demo.verify_demo(fake_request(replies), "fixture-key", TODAY, YESTERDAY)

    def test_requires_the_local_account_and_an_exact_cursor(self):
        replies = responses()
        replies[("POST", "/v1/auth/sessions", 201)]["account_id"] = "different-account"
        with self.assertRaisesRegex(demo.DemoError, "другой аккаунт"):
            demo.verify_demo(fake_request(replies), "fixture-key", TODAY, YESTERDAY)
        for cursor in ("5", 4, None):
            replies = responses()
            replies[("GET", SNAPSHOT, 200)]["cursor"] = cursor
            with self.subTest(cursor=cursor), self.assertRaisesRegex(demo.DemoError, "Курсор"):
                demo.verify_demo(fake_request(replies), "fixture-key", TODAY, YESTERDAY)

    def test_rejects_malformed_snapshot_and_revision_arrays(self):
        for field, invalid in ((SNAPSHOT, {"cursor": "4", "meals": [None, {}, {}]}), (HISTORY, None), (HISTORY, [None, None])):
            replies = responses()
            replies[("GET", field, 200)] = invalid
            with self.subTest(field=field, invalid=invalid), self.assertRaises(demo.DemoError):
                demo.verify_demo(fake_request(replies), "fixture-key", TODAY, YESTERDAY)
        replies = responses()
        replies[("GET", HISTORY, 200)].reverse()
        with self.assertRaisesRegex(demo.DemoError, "ожидаемыми ревизиями"):
            demo.verify_demo(fake_request(replies), "fixture-key", TODAY, YESTERDAY)

    def test_http_response_type_defaults_to_object_and_can_require_array(self):
        connection = MagicMock()
        response = connection.getresponse.return_value.__enter__.return_value
        response.status = 200
        request = (9321, "GET", "/fixture", 200, None, "fixture-session", None)
        with patch.object(demo, "HTTPConnection", return_value=connection):
            response.read.return_value = b'{}'
            self.assertEqual(demo.demo_request(*request), {})
            response.read.return_value = b'[{}]'
            self.assertEqual(demo.demo_request(*request, response_type=list), [{}])
            with self.assertRaisesRegex(demo.DemoError, "неожиданный формат"):
                demo.demo_request(*request)
        self.assertEqual(connection.close.call_count, 3)

    def test_http_error_does_not_copy_invalid_header_values(self):
        connection = MagicMock()
        connection.request.side_effect = ValueError("unexpected response-derived-secret")
        with patch.object(demo, "HTTPConnection", return_value=connection):
            with self.assertRaises(demo.DemoError) as error:
                demo.demo_request(9321, "GET", SNAPSHOT, 200, None, "invalid", None)
        self.assertNotIn("response-derived-secret", str(error.exception))
        connection.close.assert_called_once_with()


class VerifyWebDemoTests(unittest.TestCase):
    def test_verifies_the_same_yogurt_through_the_proxy_and_adds_only_the_web_flag(self):
        direct = fake_request(responses())
        proxy = Mock(side_effect=web_replies())
        self.assertEqual(demo.verify_demo(direct, "fixture-key", TODAY, YESTERDAY, web_request=proxy), WEB_REPORT)
        self.assertEqual(proxy.call_args_list, [
            call("POST", "/v1/auth/sessions", 201, {"credential": "fixture-key"}),
            call("GET", SNAPSHOT, 200, token="web-session"),
            call("PATCH", f"/v1/meals/{YOGURT}/portion", 200,
                 {"grams": 110, "revision": 2}, "web-session", "demo-web-yogurt-portion"),
            call("GET", SNAPSHOT, 200, token="web-session"),
            call("DELETE", "/v1/auth/session", 204, token="web-session"),
            call("GET", SNAPSHOT, 401, token="web-session"),
        ])

    def test_rejects_a_different_stand_before_writing(self):
        replies = web_replies()
        replies[1]["meals"][2]["id"] = "42345678-1234-4abc-8def-123456789abc"
        proxy = Mock(side_effect=replies)
        with self.assertRaisesRegex(demo.DemoError, "другой демостенд"):
            demo.verify_demo(fake_request(responses()), "fixture-key", TODAY, YESTERDAY, web_request=proxy)
        self.assertEqual(proxy.call_count, 2)

    def test_rejects_bad_patch_receipts_and_stale_followup_snapshots(self):
        for change in (
            lambda replies: replies[2].update(date=YESTERDAY),
            lambda replies: replies[2].update(revision=True),
            lambda replies: replies[2].update(protein_mg=15000),
            lambda replies: replies[3].update(cursor="4"),
            lambda replies: replies[3]["meals"][2].update(grams=125),
            lambda replies: replies[3]["meals"][2].update(id="42345678-1234-4abc-8def-123456789abc"),
        ):
            replies = web_replies()
            change(replies)
            with self.assertRaises(demo.DemoError):
                demo.verify_web_proxy(Mock(side_effect=replies), "fixture-key", TODAY, YESTERDAY, YOGURT)

    def test_checks_bounded_html_without_copying_response_bodies_to_diagnostics(self):
        connection = MagicMock()
        response = connection.getresponse.return_value.__enter__.return_value
        root = b'<div id="root"></div>'
        vite = b'<script type="module" src="/@vite/client"></script>'
        entry = b'<script type="module" src="/src/main.tsx"></script>'
        html = b"<html>" + vite + root + entry + b"</html>"
        with patch.object(demo, "HTTPConnection", return_value=connection) as open_connection:
            response.status = 200
            response.getheader.return_value = "text/html; charset=UTF-8"
            response.read.return_value = html
            demo.verify_web_page(demo.WEB_PORT)
            open_connection.assert_called_once_with("127.0.0.1", 5174, timeout=3)
            connection.request.assert_called_once_with("GET", "/")
            response.read.assert_called_once_with(demo.RESPONSE_LIMIT_BYTES + 1)
            for status, mime, body in (
                (302, "text/html", html),
                (200, "application/json", html),
                (200, "text/html", b"hidden-body"),
                (200, "text/html", root),
                (200, "text/html", root + entry),
                (200, "text/html", root + vite),
                (200, "text/html", html + b" " * demo.RESPONSE_LIMIT_BYTES),
            ):
                response.status = status
                response.getheader.return_value = mime
                response.read.return_value = body
                with self.subTest(status=status, mime=mime, size=len(body)), self.assertRaises(demo.DemoError) as error:
                    demo.verify_web_page(demo.WEB_PORT)
                self.assertNotIn("hidden-body", str(error.exception))
        self.assertEqual(connection.close.call_count, 8)


class DemoCheckLifecycleTests(unittest.TestCase):
    def run_check(self, stand, *, web=False, api_port=None):
        stdout, stderr = StringIO(), StringIO()
        args = ["--check", "--web"] if web else ["--check"]
        if api_port is not None:
            args.extend(("--api-port", api_port))
        with patch.object(demo, "Demo", return_value=stand) as make_stand, patch.object(demo.shutil, "which", return_value="tool"), \
                patch.object(demo, "find_web_node", return_value="node") as find_node, \
                patch.object(demo.signal, "signal"), redirect_stdout(stdout), redirect_stderr(stderr):
            status = demo.main(args)
        self.assertEqual(make_stand.call_args.kwargs, {"api_port": int(api_port) if api_port is not None else 0})
        self.assertEqual(find_node.call_count, int(web))
        stand.run.assert_called_once_with("node" if web else None, check=True)
        stand.close.assert_called_once_with()
        return status, stdout.getvalue(), stderr.getvalue()

    def test_prints_the_summary_after_cleanup(self):
        stand = Mock()
        stand.run.return_value = REPORT

        def close():
            self.assertEqual(demo.sys.stdout.getvalue(), "")
            return True

        stand.close.side_effect = close
        status, stdout, stderr = self.run_check(stand)
        self.assertEqual((status, stderr, len(stdout.splitlines())), (0, "", 1))
        self.assertEqual(json.loads(stdout), REPORT)

    def test_never_prints_success_after_failure_or_interruption(self):
        for error, closed in ((None, False), (demo.DemoError("Данные разошлись"), True), (demo.StopRequested(), True)):
            stand = Mock()
            stand.run.return_value = REPORT
            stand.run.side_effect = error
            stand.close.return_value = closed
            with self.subTest(error=error, closed=closed):
                status, stdout, stderr = self.run_check(stand)
                self.assertEqual((status, stdout), (1, ""))
                if error is not None:
                    self.assertTrue(stderr)

    def test_web_check_reports_success_only_after_cleanup(self):
        for closed in (True, False):
            stand = Mock()
            stand.run.return_value = WEB_REPORT

            def close():
                self.assertEqual(demo.sys.stdout.getvalue(), "")
                return closed

            stand.close.side_effect = close
            status, stdout, stderr = self.run_check(stand, web=True)
            self.assertEqual(stderr, "")
            if closed:
                self.assertEqual((status, json.loads(stdout)), (0, WEB_REPORT))
            else:
                self.assertEqual((status, stdout), (1, ""))

    def test_passes_explicit_port_with_existing_check_modes(self):
        for raw_port, web in (("1", False), ("65535", False), ("018740", True)):
            stand = Mock()
            stand.run.return_value = WEB_REPORT if web else REPORT
            stand.close.return_value = True
            with self.subTest(port=raw_port, web=web):
                status, stdout, stderr = self.run_check(stand, web=web, api_port=raw_port)
                self.assertEqual((status, json.loads(stdout), stderr), (0, stand.run.return_value, ""))

    def test_rejects_invalid_port_before_creating_demo(self):
        for raw_port in ("", "0", "000", "-1", "65536", "12.5", "1_8740", "порт", "１２"):
            with self.subTest(port=raw_port):
                stderr = StringIO()
                with patch.object(demo, "Demo") as make_stand, redirect_stderr(stderr), self.assertRaises(SystemExit) as error:
                    demo.main(["--api-port", raw_port])
                self.assertEqual(error.exception.code, 2)
                self.assertIn("от 1 до 65535", stderr.getvalue())
                make_stand.assert_not_called()


class DemoRestartTests(unittest.TestCase):
    def make_stand(self, *, api_port=0):
        stand = demo.Demo(SimpleNamespace(requested=False), api_port=api_port)
        self.addCleanup(demo.shutil.rmtree, stand.directory, ignore_errors=True)
        stand.data.mkdir()
        stand.server = Mock()
        stand.postgres = Mock()
        for process in (stand.server, stand.postgres):
            process.poll.return_value = None
            process.wait.return_value = 0
        return stand

    def test_start_api_binds_loopback_and_checks_the_reported_port(self):
        for requested, reported in ((0, 9123), (18740, 18740), (18740, 9123)):
            with self.subTest(requested=requested, reported=reported):
                stand = self.make_stand(api_port=requested)
                process = Mock()
                binary = stand.directory / "server"
                with patch.object(stand, "start_process", return_value=process) as startup, \
                        patch.object(stand, "wait_for_log", return_value=("", str(reported))):
                    if requested and requested != reported:
                        with self.assertRaisesRegex(demo.DemoError, "9123 вместо заданного 18740"):
                            stand.start_api(binary, "fixture-key", stand.directory / "server.log")
                    else:
                        self.assertEqual(stand.start_api(binary, "fixture-key", stand.directory / "server.log"), reported)
                startup.assert_called_once()
                self.assertEqual(startup.call_args.args[1]["DAILY_HTTP_ADDR"], f"127.0.0.1:{requested}")
                self.assertIs(stand.server, process)

    def test_restart_reuses_fixed_port_after_stopping_api_and_database(self):
        stand = self.make_stand(api_port=18740)
        old_api, old_postgres = stand.server, stand.postgres
        binary, environment = stand.directory / "server", {"PATH": "fixture"}
        new_postgres, new_api = Mock(), Mock()
        sequence = Mock()
        sequence.attach_mock(old_api.send_signal, "stop_api")
        sequence.attach_mock(old_postgres.send_signal, "stop_postgres")
        pid = stand.data / "postmaster.pid"
        pid.write_text("123", encoding="ascii")

        def finish_postgres(*, timeout):
            pid.unlink()
            return 0

        old_postgres.wait.side_effect = finish_postgres
        startup = Mock(side_effect=[new_postgres, new_api])
        sequence.attach_mock(startup, "start_process")
        with patch.object(stand, "start_process", startup), \
                patch.object(stand, "wait_for_log", side_effect=[None, ("", "18740")]) as readiness:
            self.assertEqual(stand.restart_backend(binary, "fixture-key", environment), 18740)
        self.assertEqual([entry[0] for entry in sequence.mock_calls],
                         ["stop_api", "stop_postgres", "start_process", "start_process"])
        old_api.send_signal.assert_called_once_with(demo.signal.SIGTERM)
        old_postgres.send_signal.assert_called_once_with(demo.signal.SIGINT)
        postgres_args, postgres_env, postgres_log = startup.call_args_list[0].args
        self.assertEqual((postgres_args[:3], postgres_env, postgres_log.name),
                         (["postgres", "-D", stand.data], environment, "postgres-restart.log"))
        api_args, api_env, api_log = startup.call_args_list[1].args
        self.assertEqual((api_args, api_env["DAILY_DEV_TOKEN"], api_log.name),
                         ([binary], "fixture-key", "server-restart.log"))
        self.assertEqual(api_env["DAILY_HTTP_ADDR"], "127.0.0.1:18740")
        self.assertEqual([entry.args[0] for entry in readiness.call_args_list], [new_postgres, new_api])
        self.assertIs(stand.postgres, new_postgres)
        self.assertIs(stand.server, new_api)

    def test_restart_refuses_unclean_api_stop_or_a_remaining_postmaster_pid(self):
        for failure in ("already exited", "timeout", "nonzero", "postgres pid"):
            with self.subTest(failure=failure):
                stand = self.make_stand()
                old_api, old_postgres = stand.server, stand.postgres
                if failure == "already exited":
                    old_api.poll.return_value = 0
                elif failure == "timeout":
                    old_api.wait.side_effect = subprocess.TimeoutExpired("server", 8)
                elif failure == "nonzero":
                    old_api.wait.return_value = -15
                else:
                    (stand.data / "postmaster.pid").write_text("123", encoding="ascii")
                with patch.object(stand, "start_process") as startup, self.assertRaisesRegex(demo.DemoError, "штатно"):
                    stand.restart_backend(Path("server"), "fixture-key", {})
                startup.assert_not_called()
                self.assertIs(stand.postgres, old_postgres)
                if failure == "postgres pid":
                    self.assertIsNone(stand.server)
                else:
                    self.assertIs(stand.server, old_api)
                    old_postgres.send_signal.assert_not_called()

    def test_failed_second_api_readiness_leaves_both_new_handles_for_cleanup(self):
        stand = self.make_stand()
        new_postgres, new_api = Mock(), Mock()
        for process in (new_postgres, new_api):
            process.wait.return_value = 0
        with patch.object(stand, "start_process", side_effect=[new_postgres, new_api]), \
                patch.object(stand, "wait_for_log", side_effect=[None, demo.DemoError("Второй API не запустился")]):
            with self.assertRaisesRegex(demo.DemoError, "Второй API"):
                stand.restart_backend(Path("server"), "fixture-key", {})
        self.assertIs(stand.postgres, new_postgres)
        self.assertIs(stand.server, new_api)
        self.assertTrue(stand.close())
        new_api.send_signal.assert_called_once_with(demo.signal.SIGTERM)
        new_postgres.send_signal.assert_called_once_with(demo.signal.SIGINT)


if __name__ == "__main__":
    unittest.main()
