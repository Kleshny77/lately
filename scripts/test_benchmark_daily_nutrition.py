from contextlib import ExitStack, redirect_stderr, redirect_stdout
from io import StringIO
import unittest
from unittest.mock import Mock, call, patch

import benchmark_daily_nutrition as bench


class DailyNutritionBenchmarkTests(unittest.TestCase):
    def test_measures_first_validated_day_and_complete_window_in_order(self):
        days = [bench.expected_summary(0), bench.expected_summary(1)]
        request = Mock(side_effect=days)
        with patch.object(bench, "perf_counter_ns", side_effect=[100, 140, 275]):
            self.assertEqual(bench.measure_round(request, "synthetic", days), (40, 175))
        self.assertEqual(request.call_args_list, [
            call("GET", "/v1/nutrition/days/2024-01-01", 200, token="synthetic"),
            call("GET", "/v1/nutrition/days/2024-01-02", 200, token="synthetic"),
        ])

    def test_uses_midpoint_median_and_nearest_rank_p95(self):
        samples = [value * 1_000_000 for value in range(30, 0, -1)]
        self.assertEqual(bench.percentiles_ms(samples), {"p50": 15.5, "p95": 29})

    def test_wrong_response_suppresses_report_and_cleans_up(self):
        day = bench.expected_summary(0)
        wrong = {**day, "known_protein_mg": float(day["known_protein_mg"])}
        stand = Mock()
        output, errors = StringIO(), StringIO()
        def run_with_wrong_response(_stand):
            return bench.measure_round(Mock(return_value=wrong), "synthetic", [day])

        with ExitStack() as test:
            test.enter_context(patch.object(bench.shutil, "which", return_value="/synthetic/tool"))
            test.enter_context(patch.object(bench.signal, "signal"))
            test.enter_context(patch.object(bench, "Demo", return_value=stand))
            test.enter_context(patch.object(bench, "benchmark", side_effect=run_with_wrong_response))
            test.enter_context(redirect_stdout(output))
            test.enter_context(redirect_stderr(errors))
            self.assertEqual(bench.main([]), 1)
        stand.close.assert_called_once_with()
        self.assertEqual(output.getvalue(), "")
        self.assertIn("Неверная тестовая сводка", errors.getvalue())
