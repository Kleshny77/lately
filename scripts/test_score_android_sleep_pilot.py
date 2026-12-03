from contextlib import redirect_stderr, redirect_stdout
from io import StringIO
import json
import unittest
from unittest.mock import patch

import score_android_sleep_pilot as pilot


def night(day, **updates):
    return {
        "date": f"2026-12-{day:02}",
        "time_zone": "Europe/Moscow",
        "reference_start": f"2026-12-{day:02}T00:45:00+03:00",
        "fallback_at": f"2026-12-{day:02}T03:00:00+03:00",
        "phone_status": "successful",
        "phone_start": f"2026-12-{day:02}T01:15:00+03:00",
        **updates,
    }


class AndroidSleepPilotTests(unittest.TestCase):
    def test_compares_both_options_on_same_nights_and_counts_missing_coverage(self):
        report = pilot.score({"dataset": "synthetic", "nights": [
            night(2, meal_times=[f"2026-12-02T{at}:00+03:00" for at in ("00:45", "01:15", "02:59", "03:00")]),
            night(3, phone_start="2026-12-03T00:15:00+03:00", meal_times=[
                "2026-12-03T00:15:00+03:00", "2026-12-03T00:45:00+03:00",
            ]),
            night(4, phone_status="missing_data", meal_times=["2026-12-04T01:00:00+03:00"]),
            night(5, phone_start="2026-12-05T05:00:00+03:00"),
            night(6, reference_start=None),
        ]})

        self.assertTrue(report["synthetic"])
        self.assertEqual(report["coverage"], {"reference_nights": 4, "paired_nights": 2, "fraction": 0.5})
        self.assertEqual(report["successful_outside_window"], 1)
        self.assertEqual(report["phone_status_counts"], {
            "successful": 4, "missing_data": 1, "not_detected": 0, "not_delivered": 0, "ambiguous": 0,
        })
        self.assertEqual(report["paired"]["phone"], {
            "nights": 2, "median_absolute_minutes": 30, "p90_absolute_minutes": 30,
            "median_signed_minutes": 0, "meal_count": 6, "meal_errors": 2,
        })
        self.assertEqual(report["paired"]["fallback"]["meal_errors"], 4)
        self.assertEqual(report["all_reference_nights"]["phone_or_fallback"]["meal_errors"], 3)
        self.assertEqual(report["all_reference_nights"]["fallback"]["meal_errors"], 5)

    def test_uses_current_zone_and_half_open_windows_including_awake_evidence(self):
        report = pilot.score({"dataset": "pilot", "nights": [
            night(2, phone_start="2026-12-01T19:00:00Z", reference_start=None, awake_intervals=[{
                "start": "2026-12-01T19:00:00Z", "end": "2026-12-01T21:00:00Z",
            }]),
            night(3, phone_start="2026-12-03T04:59:59+03:00", awake_intervals=[{
                "start": "2026-12-02T21:00:00+03:00", "end": "2026-12-03T04:59:59+03:00",
            }]),
            night(4, phone_start="2026-12-03T21:59:59+03:00"),
            night(5, phone_start="2026-12-03T23:00:00+03:00"),
        ]})
        self.assertFalse(report["synthetic"])
        self.assertEqual(report["coverage"]["paired_nights"], 1)
        self.assertEqual(report["successful_outside_window"], 2)
        self.assertEqual(report["awake_evidence"], {
            "nights": 2, "nights_with_candidate": 2, "candidate_onsets_during_awake": 1,
        })

    def test_measures_elapsed_time_when_local_clock_repeats(self):
        report = pilot.score({"dataset": "synthetic", "nights": [night(
            2, date="2026-10-25", time_zone="Europe/Berlin", reference_start="2026-10-25T02:30:00+02:00",
            phone_start="2026-10-25T02:30:00+01:00", fallback_at="2026-10-25T03:00:00+01:00",
            meal_times=["2026-10-25T02:30:00+02:00", "2026-10-25T02:30:00+01:00"],
        )]})
        self.assertEqual(report["paired"]["phone"]["median_signed_minutes"], 60)
        self.assertEqual(report["paired"]["phone"]["meal_errors"], 1)

    def test_pairs_by_account_date_without_restricting_reference_to_phone_window(self):
        report = pilot.score({"dataset": "synthetic", "nights": [night(
            3, reference_start="2026-12-03T03:30:00Z", fallback_at="2026-12-02T18:00:00Z",
        )]})
        self.assertEqual(report["coverage"], {"reference_nights": 1, "paired_nights": 1, "fraction": 1})
        self.assertEqual(report["paired"]["phone"]["median_signed_minutes"], -315)

    def test_calculates_p90_as_nearest_rank_on_observed_errors(self):
        report = pilot.score({"dataset": "synthetic", "nights": [
            night(day, phone_start=f"2026-12-{day:02}T00:{45 + day:02}:00+03:00")
            for day in range(1, 11)
        ]})
        self.assertEqual(report["paired"]["phone"]["median_absolute_minutes"], 5.5)
        self.assertEqual(report["paired"]["phone"]["p90_absolute_minutes"], 9)

    def test_returns_null_metrics_without_observations(self):
        empty = pilot.score({"dataset": "synthetic", "nights": []})
        self.assertIsNone(empty["coverage"]["fraction"])
        self.assertIsNone(empty["paired"]["phone"]["median_absolute_minutes"])
        no_estimate = pilot.score({"dataset": "synthetic", "nights": [
            night(2, phone_status="not_delivered", phone_start=None),
            night(3, phone_status="not_detected", phone_start=None),
            night(4, phone_status="ambiguous", phone_start=None),
        ]})
        self.assertEqual(no_estimate["coverage"], {"reference_nights": 3, "paired_nights": 0, "fraction": 0})
        self.assertEqual(no_estimate["phone_status_counts"]["ambiguous"], 1)
        self.assertIsNone(no_estimate["paired"]["phone"]["p90_absolute_minutes"])
        self.assertEqual(no_estimate["all_reference_nights"]["phone_or_fallback"],
                         no_estimate["all_reference_nights"]["fallback"])

    def test_rejects_bad_rows_with_field_context_and_no_raw_values(self):
        invalid_rows = [
            (night(2, time_zone="invalid/Private"), "time_zone"),
            (night(2, fallback_at="2026-12-02T03:00:00"), "fallback_at"),
            (night(2, fallback_at="2026-12-02T03:00:00-00:00"), "fallback_at"),
            (night(2, phone_start="2026-12-02T03:00:00.0000001Z"), "phone_start"),
            (night(2, phone_status="not_detected"), "phone_start"),
            (night(2, phone_status="ambiguous"), "phone_start"),
            (night(2, phone_start=None), "phone_start"),
            (night(2, date="2026-02-31"), "date"),
            (night(2, reference_start="2026-02-31T00:00:00Z"), "reference_start"),
            (night(2, reference_start="2026-11-30T20:59:59Z"), "reference_start"),
            (night(2, fallback_at="2026-12-02T21:00:00Z"), "fallback_at"),
            (night(2, awake_intervals=[{"start": "2026-12-02T01:00:00Z", "end": "2026-12-02T00:00:00Z"}]),
             "awake_intervals"),
        ]
        for row, field in invalid_rows:
            with self.subTest(field=field), self.assertRaisesRegex(ValueError, f"Ночь 1: {field}"):
                pilot.score({"dataset": "pilot", "nights": [row]})
        with self.assertRaisesRegex(ValueError, "Ночь 2: date: повтор даты"):
            pilot.score({"dataset": "pilot", "nights": [night(2), night(2)]})

    def test_cli_prints_only_aggregate_report(self):
        output = StringIO()
        with patch.object(pilot.sys, "stdin", StringIO(json.dumps({"dataset": "synthetic", "nights": [night(2)]}))), \
                redirect_stdout(output):
            self.assertEqual(pilot.main([]), 0)
        self.assertEqual(json.loads(output.getvalue())["coverage"]["paired_nights"], 1)
        self.assertNotIn("2026-12-02", output.getvalue())
        output, errors = StringIO(), StringIO()
        with patch.object(pilot.sys, "stdin", StringIO('{"private":"value"')), \
                redirect_stdout(output), redirect_stderr(errors):
            self.assertEqual(pilot.main([]), 1)
        self.assertEqual(output.getvalue(), "")
        self.assertNotIn("private", errors.getvalue())
