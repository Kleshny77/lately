"""Verify ordered mixed-plan execution and replay with an in-memory transport."""

from copy import deepcopy
import unittest
from unittest.mock import Mock

from plan_meal_return_mixed import plan
from rehearse_meal_return_mixed import RehearsalError, apply_plan
from test_audit_meal_return_mixed import fixture


ROUTES = {
    "create_meal": ("/v2/records/meal", "native"),
    "correct_portion": ("/v2/record/edit", "record_edit"),
    "hide_meal": ("/v2/record/visibility", "record_visibility"),
}
PRIVATE = "fixture-private-response"


def compiled(order=("create_meal", "correct_portion", "hide_meal")):
    return plan(fixture(order))[1]


def expected_calls(commands):
    return [(ROUTES[command["operation"]][0], command["body"], command["idempotency_key"]) for command in commands]


def receipt_ids(commands):
    return [f'{ROUTES[command["operation"]][1]}:{command["idempotency_key"]}' for command in commands]


class MixedMealReturnRehearsalTests(unittest.TestCase):
    def test_calls_in_journal_order_and_preserves_compiled_request_bodies(self):
        commands = compiled(("hide_meal", "create_meal", "correct_portion"))
        original = deepcopy(commands)
        calls = []
        ids = receipt_ids(commands)

        def post(path, body, key):
            calls.append((path, deepcopy(body), key))
            body.get("fields", body)["transport_touched"] = True
            return 200, {"id": ids[len(calls) - 1], "created": True}

        self.assertEqual(apply_plan(commands, post), [{"id": identifier, "created": True} for identifier in ids])
        self.assertEqual(calls, expected_calls(original))
        self.assertEqual(commands, original)

    def test_preflight_rejects_any_bad_step_before_first_request(self):
        for change in (
            lambda commands: commands.pop(),
            lambda commands: commands[2].update(extra=PRIVATE),
            lambda commands: commands[2].update(operation="unsupported"),
            lambda commands: commands[2].update(operation=commands[1]["operation"]),
            lambda commands: commands[2].update(body=[]),
            lambda commands: commands[2]["body"].update(active=True),
            lambda commands: commands[2]["body"].update(revision="bad"),
            lambda commands: commands[2].update(idempotency_key=commands[0]["idempotency_key"]),
            lambda commands: commands[2].update(idempotency_key=PRIVATE),
            lambda commands: commands[2]["body"].update(record_id=commands[1]["body"]["record_id"]),
            lambda commands: commands[2]["body"].update(record_id=f'native:{commands[0]["idempotency_key"]}'),
            lambda commands: commands[2]["body"].update(record_id=" " + commands[1]["body"]["record_id"]),
            lambda commands: commands[2]["body"].update(record_id="overlong" * 26),
            lambda commands: commands[2]["body"].update(record_id="bad\x00target"),
            lambda commands: commands[2]["body"].update(record_id="bad\ud800target"),
            lambda commands: commands[1]["body"]["fields"].update(protein_g=-1),
            lambda commands: commands[1]["body"]["fields"].update(protein_g=float("inf")),
            lambda commands: commands[1]["body"]["fields"].update(protein_g=float("nan")),
        ):
            commands = compiled()
            change(commands)
            post = Mock()
            with self.assertRaises(RehearsalError) as error:
                apply_plan(commands, post)
            self.assertNotIn(PRIVATE, str(error.exception))
            post.assert_not_called()

    def test_retries_same_plan_after_losing_a_committed_reply(self):
        commands = compiled(("correct_portion", "create_meal", "hide_meal"))
        expected = expected_calls(commands)
        ids = receipt_ids(commands)
        receipt_by_key = dict(zip((command["idempotency_key"] for command in commands), ids))
        writes = {}
        calls = []

        def post(path, body, key):
            calls.append((path, body, key))
            created = key not in writes
            if created:
                writes[key] = (path, deepcopy(body))
            else:
                self.assertEqual(writes[key], (path, body))
            if len(calls) == 2:
                raise OSError(PRIVATE)
            return 200, {"id": receipt_by_key[key], "created": created}

        with self.assertRaisesRegex(RehearsalError, "Шаг 2") as error:
            apply_plan(commands, post)
        self.assertNotIn(PRIVATE, str(error.exception))
        self.assertEqual(calls, expected[:2])
        self.assertEqual(len(writes), 2)
        self.assertEqual(apply_plan(commands, post), [
            {"id": ids[0], "created": False}, {"id": ids[1], "created": False}, {"id": ids[2], "created": True},
        ])
        self.assertEqual(calls, expected[:2] + expected)
        self.assertEqual(len(writes), 3)

    def test_conflict_or_invalid_receipt_stops_before_following_command(self):
        commands = compiled()
        ids = receipt_ids(commands)
        for reply, message in (
            ((409, {"detail": PRIVATE}), "Шаг 2: HTTP 409"),
            ((200, {"id": commands[1]["body"]["record_id"], "created": True}), "Шаг 2: неверное подтверждение"),
            ((200, {"id": ids[1], "created": 1}), "Шаг 2: неверное подтверждение"),
            ((200, PRIVATE), "Шаг 2: неверное подтверждение"),
            (PRIVATE, "Шаг 2: неверная форма"),
        ):
            with self.subTest(reply=reply):
                post = Mock(side_effect=[(200, {"id": ids[0], "created": True}), reply])
                with self.assertRaisesRegex(RehearsalError, message) as error:
                    apply_plan(commands, post)
                self.assertNotIn(PRIVATE, str(error.exception))
                self.assertEqual([call.args for call in post.call_args_list], expected_calls(commands)[:2])


if __name__ == "__main__":
    unittest.main()
