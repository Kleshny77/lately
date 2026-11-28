"""Exercise the demo check through synthetic HTTP responses and a fake stand."""

from contextlib import redirect_stderr, redirect_stdout
from io import StringIO
import json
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


class DemoCheckLifecycleTests(unittest.TestCase):
    def run_check(self, stand):
        stdout, stderr = StringIO(), StringIO()
        with patch.object(demo, "Demo", return_value=stand), patch.object(demo.shutil, "which", return_value="tool"), \
                patch.object(demo.signal, "signal"), redirect_stdout(stdout), redirect_stderr(stderr):
            status = demo.main(["--check"])
        stand.run.assert_called_once_with(None, check=True)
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

    def test_check_and_web_are_mutually_exclusive(self):
        stderr = StringIO()
        with redirect_stderr(stderr), self.assertRaises(SystemExit) as interrupted:
            demo.main(["--check", "--web"])
        self.assertEqual(interrupted.exception.code, 2)


if __name__ == "__main__":
    unittest.main()
