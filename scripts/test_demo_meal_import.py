"""Check the rehearsal rejects plan drift and an unstable first receipt."""

import unittest
from unittest.mock import Mock, patch

from demo_meal_import import AuditError, EXPECTED_MEALS, plan, prepare_plan, synthetic_export, verify_retry


class DemoMealImportTests(unittest.TestCase):
    def test_expected_values_are_independent_of_the_export_planner(self):
        report, candidates = plan(synthetic_export())
        candidates[1]["body"]["protein_mg_per_100g"] = None
        candidates[1]["expected_protein_mg"] = None
        with patch("demo_meal_import.plan", return_value=(report, candidates)), \
                self.assertRaisesRegex(AuditError, "датами, порциями или белком"):
            prepare_plan()

    def test_replay_stops_before_later_creations_if_identity_or_timestamp_changed(self):
        first = {**EXPECTED_MEALS[0], "id": "12345678-1234-4abc-8def-123456789abc",
                 "recorded_at": "2026-11-29T02:00:00Z", "revision": 1}
        candidates = prepare_plan()
        for changed in (
            {"id": "22345678-1234-4abc-8def-123456789abc"}, {"recorded_at": "2026-11-29T02:00:01Z"},
        ):
            request = Mock(return_value={**first, **changed})
            with self.subTest(changed=changed), self.assertRaisesRegex(AuditError, "ранее выданный ID"):
                verify_retry(request, "fixture-session", candidates, first)
            request.assert_called_once_with(
                "POST", "/v1/meals", 201, candidates[0]["body"], "fixture-session", candidates[0]["idempotency_key"],
            )


if __name__ == "__main__":
    unittest.main()
