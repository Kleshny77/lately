"""Run the incident workflow's shell step with a private stand-in for gh."""

import json
from pathlib import Path
import re
import shutil
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest


WORKFLOW = Path(__file__).resolve().parents[1] / ".github/workflows/ci-failure.yml"
STEP_NAME = "Create one issue for the failed run"
REPOSITORY = "fixture-owner/fixture-repo"
RUN_ID = "34567890123"
RUN_URL = f"https://github.com/{REPOSITORY}/actions/runs/{RUN_ID}"
HEAD_SHA = "d" * 40
TITLE = f"CI failed: run {RUN_ID}"
LIST_ARGUMENTS = [
    "api", "--method", "GET", "--paginate", f"repos/{REPOSITORY}/issues",
    "-f", "state=all", "-f", "labels=ci-failure", "-F", "per_page=100",
]
CREATE_ARGUMENTS = [
    "issue", "create", "--repo", REPOSITORY, "--label", "ci-failure", "--title", TITLE, "--body-file", "-",
]

FAKE_GH = """\
import json
import os
from pathlib import Path
import sys

arguments = sys.argv[1:]
if any(name in os.environ for name in ("GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN")):
    raise SystemExit("Credential environment reached the test double")
fixture = Path(os.environ["CI_TEST_FIXTURE"])
pages = json.loads(fixture.read_text())
create = arguments[:2] == ["issue", "create"]
body = sys.stdin.read() if create else ""
with Path(os.environ["CI_TEST_CALLS"]).open("a") as calls:
    print(json.dumps({"arguments": arguments, "body": body}), file=calls)

if arguments[:1] == ["api"]:
    for page in pages:
        print(json.dumps(page))
    mode = os.environ["CI_TEST_LIST_MODE"]
    if mode == "error":
        raise SystemExit(2)
    if mode == "malformed":
        print("{invalid JSON")
elif create:
    title = arguments[arguments.index("--title") + 1]
    pages[-1].append({"title": title, "number": 101, "state": "open"})
    fixture.write_text(json.dumps(pages))
    print("https://example.invalid/issues/101")
else:
    raise SystemExit("Unexpected gh command")
"""


def incident_script(workflow):
    """Extract the literal run block of this one, named workflow step."""
    lines = workflow.splitlines()
    step = re.compile(rf"( *)- name: {re.escape(STEP_NAME)}")
    matches = [(index, len(match[1])) for index, line in enumerate(lines) if (match := step.fullmatch(line))]
    if len(matches) != 1:
        raise ValueError(f"Expected one workflow step named {STEP_NAME!r}")
    index, indent = matches[0]
    step_lines = []
    for line in lines[index + 1:]:
        if line.strip() and not line.startswith(" " * (indent + 1)):
            break
        step_lines.append(line)
    run_line = " " * (indent + 2) + "run: |"
    runs = [index for index, line in enumerate(step_lines) if line == run_line]
    if len(runs) != 1:
        raise ValueError(f"Expected one literal run block under {STEP_NAME!r}")
    body_prefix = " " * (indent + 4)
    body = []
    for line in step_lines[runs[0] + 1:]:
        if line.strip() and not line.startswith(body_prefix):
            break
        body.append(line[len(body_prefix):])
    if not any(line.strip() for line in body):
        raise ValueError(f"The run block under {STEP_NAME!r} is empty")
    return "\n".join(body) + "\n"


class CIIncidentTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        bash, jq = shutil.which("bash"), shutil.which("jq")
        if not bash or not jq:
            raise unittest.SkipTest("CI incident tests require bash and jq")
        cls.bash, cls.jq = Path(bash).resolve(), Path(jq).resolve()
        cls.script = incident_script(WORKFLOW.read_text(encoding="utf-8"))

    def setUp(self):
        temporary = TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.directory = Path(temporary.name)
        tools = self.directory / "bin"
        tools.mkdir()
        (tools / "jq").symlink_to(self.jq)
        gh = tools / "gh"
        gh.write_text('#!/bin/sh\nexec "$CI_TEST_PYTHON" -I -B "$CI_TEST_FAKE_GH" "$@"\n', encoding="utf-8")
        gh.chmod(0o700)
        fake_gh = self.directory / "fake_gh.py"
        fake_gh.write_text(FAKE_GH, encoding="utf-8")
        self.fixture = self.directory / "issues.json"
        self.calls = self.directory / "calls.jsonl"
        self.handler = self.directory / "handler.sh"
        self.handler.write_text(self.script, encoding="utf-8")
        # Bash only sees the two test tools and an explicit synthetic environment.
        self.environment = {
            "PATH": str(tools), "HOME": str(self.directory), "LC_ALL": "C",
            "CI_TEST_PYTHON": str(Path(sys.executable).resolve()), "CI_TEST_FAKE_GH": str(fake_gh),
            "CI_TEST_FIXTURE": str(self.fixture), "CI_TEST_CALLS": str(self.calls),
            "GITHUB_REPOSITORY": REPOSITORY, "RUN_ID": RUN_ID, "RUN_URL": RUN_URL, "HEAD_SHA": HEAD_SHA,
        }
        self.load_pages([[]])

    def load_pages(self, pages):
        self.fixture.write_text(json.dumps(pages), encoding="utf-8")
        self.calls.write_text("", encoding="utf-8")

    def run_incident(self, *, conclusion="failure", mode="ok"):
        return subprocess.run(
            [self.bash, "--noprofile", "--norc", "-e", "-o", "pipefail", str(self.handler)],
            cwd=self.directory, env={**self.environment, "CONCLUSION": conclusion, "CI_TEST_LIST_MODE": mode},
            stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=10,
        )

    def assert_calls(self, expected):
        calls = [json.loads(line) for line in self.calls.read_text(encoding="utf-8").splitlines()]
        self.assertEqual([call["arguments"] for call in calls], expected)
        return calls

    def test_creates_one_issue_with_the_run_link_and_commit_for_both_conclusions(self):
        for conclusion in ("failure", "timed_out"):
            with self.subTest(conclusion=conclusion):
                self.load_pages([[]])
                result = self.run_incident(conclusion=conclusion)
                self.assertEqual(result.returncode, 0, result.stderr)
                calls = self.assert_calls([LIST_ARGUMENTS, CREATE_ARGUMENTS])
                body = calls[1]["body"]
                self.assertIn(f"GitHub Actions finished with `{conclusion}`.", body)
                self.assertIn(f"- Run: [{RUN_ID}]({RUN_URL})", body)
                self.assertIn(f"- Commit: `{HEAD_SHA}`", body)

    def test_same_event_after_creation_does_not_open_another_issue(self):
        for _ in range(2):
            result = self.run_incident()
            self.assertEqual(result.returncode, 0, result.stderr)
        self.assert_calls([LIST_ARGUMENTS, CREATE_ARGUMENTS, LIST_ARGUMENTS])

    def test_open_or_closed_matching_issue_on_second_page_suppresses_creation(self):
        for state in ("open", "closed"):
            with self.subTest(state=state):
                self.load_pages([[{"title": "CI failed: run 7", "number": 6, "state": "open"}],
                                 [{"title": TITLE, "number": 53, "state": state}]])
                result = self.run_incident()
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assert_calls([LIST_ARGUMENTS])

    def test_same_titled_pr_or_issue_about_a_different_run_is_ignored(self):
        for row in (
            {"title": TITLE, "number": 17, "state": "open", "pull_request": {"url": "https://example.invalid/pr/17"}},
            {"title": "CI failed: run 7", "number": 6, "state": "closed"},
        ):
            with self.subTest(row=row):
                self.load_pages([[row], []])
                result = self.run_incident()
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assert_calls([LIST_ARGUMENTS, CREATE_ARGUMENTS])

    def test_failed_or_malformed_issue_listing_stops_before_create(self):
        for mode in ("error", "malformed"):
            with self.subTest(mode=mode):
                self.load_pages([[], []])
                result = self.run_incident(mode=mode)
                self.assertNotEqual(result.returncode, 0)
                self.assert_calls([LIST_ARGUMENTS])


if __name__ == "__main__":
    unittest.main()
