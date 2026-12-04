import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import watch_codex_catalog_version as watcher

ISSUES = "/repos/clawogre/flashclaw/issues"


class FakeGitHub:
    def __init__(self):
        self.release = self.stable("0.173.0")
        self.releases = [
            dict(self.stable("0.174.0-rc.1"), prerelease=True),
            self.release,
        ]
        self.issues = []
        self.calls = []
        self.writes = []
        self.fail_method = None

    @staticmethod
    def stable(version):
        return {"tag_name": f"rust-v{version}", "draft": False, "prerelease": False}

    def __call__(self, method, path, *, token=None, payload=None):
        self.calls.append((method, path, token))
        if method == self.fail_method:
            raise watcher.WatchError(f"synthetic {method} failure")
        if method == "GET":
            if path == watcher.LATEST and token is None:
                return self.release
            if path == "/repos/openai/codex/releases":
                return self.releases
            if path.startswith(ISSUES + "?state=open&") and token == "fake":
                page = int(path.rsplit("=", 1)[1])
                opened = [issue for issue in self.issues if issue["state"] == "open"]
                return opened[(page - 1) * 100 : page * 100]
        if method == "POST" and path == ISSUES and token == "fake":
            issue = {
                **payload,
                "number": len(self.issues) + 1,
                "state": "open",
                "user": {"login": watcher.BOT},
                "comments": [],
            }
            self.writes.append((method, path, payload))
            self.issues.append(issue)
            return {**issue, "labels": [{"name": label} for label in issue["labels"]]}
        if method == "PATCH" and path.startswith(ISSUES + "/") and token == "fake":
            number = int(path.rsplit("/", 1)[1])
            issue = next(issue for issue in self.issues if issue["number"] == number)
            self.writes.append((method, path, payload))
            issue.update(payload)
            return issue
        raise AssertionError((method, path, token))


class WatchCatalogVersionTests(unittest.TestCase):
    def setUp(self):
        directory = self.enterContext(tempfile.TemporaryDirectory())
        self.catalog = Path(directory) / "catalog.go"
        self.set_catalog("0.172.0")
        self.api = FakeGitHub()
        self.enterContext(
            patch("urllib.request.OpenerDirector.open", side_effect=AssertionError("network"))
        )

    def set_catalog(self, version):
        self.catalog.write_text(
            f'package codex\n\nconst (\n\tcatalogClientVersion = "{version}"\n)\n',
            encoding="utf-8",
        )

    def watch(self):
        watcher.watch("fake", catalog=self.catalog, api=self.api)

    def test_tracks_latest_stable_once(self):
        self.watch()
        self.watch()
        self.assertEqual(len(self.api.issues), 1)
        self.assertEqual(len(self.api.writes), 1)
        issue = self.api.issues[0]
        self.assertEqual(issue["labels"], ["confirmed"])
        self.assertIn("`0.172.0`", issue["body"])
        self.assertIn(watcher.RELEASE_URL + "0.173.0", issue["body"])
        self.assertIn("Verify catalog compatibility", issue["body"])
        self.assertNotIn("0.174.0", issue["body"])

    def test_version_changes_update_only_owned_lines(self):
        self.watch()
        issue = self.api.issues[0]
        issue["body"] = "Manual intro\n" + issue["body"].replace(
            watcher.END_MARKER, "Manual detail\n" + watcher.END_MARKER
        ) + "Manual footer\n"
        issue["comments"].append("Manual comment")
        issue["labels"].append("manual-label")
        old_body = issue["body"]

        self.api.release = self.api.stable("0.174.0")
        self.watch()
        self.assertEqual(issue["body"], old_body.replace("0.173.0", "0.174.0"))
        self.set_catalog("0.173.0")
        self.watch()
        self.assertEqual(
            issue["body"], old_body.replace("0.173.0", "0.174.0").replace("0.172.0", "0.173.0")
        )
        self.assertEqual(issue["comments"], ["Manual comment"])
        self.assertEqual(issue["labels"], ["confirmed", "manual-label"])
        self.assertEqual(len(self.api.issues), 1)
        self.assertEqual([write[0] for write in self.api.writes], ["POST", "PATCH", "PATCH"])

    def test_reuses_issue_with_pre_migration_markers(self):
        body = (
            "<!-- boredbot/flashclaw:watch-codex-catalog-version:v1 -->\n"
            "- FlashClaw catalog client version: `0.172.0`\n"
            "- Latest stable Codex release: [`rust-v0.173.0`]"
            "(https://github.com/openai/codex/releases/tag/rust-v0.173.0)\n"
            "<!-- /boredbot/flashclaw:watch-codex-catalog-version:v1 -->"
        )
        issue = {
            "number": 42,
            "state": "open",
            "user": {"login": "github-actions[bot]"},
            "body": body,
        }
        self.api.issues.append(issue)
        self.watch()
        self.assertEqual(self.api.writes, [])

        self.api.release = self.api.stable("0.174.0")
        self.watch()
        expected_body = body.replace("0.173.0", "0.174.0")
        self.assertEqual(self.api.writes, [("PATCH", f"{ISSUES}/42", {"body": expected_body})])
        self.assertEqual(len(self.api.issues), 1)
        self.assertEqual(issue["body"], expected_body)

    def test_recreates_after_manual_close(self):
        self.watch()
        old_issue = self.api.issues[0]
        old_issue["state"] = "closed"
        expected = old_issue.copy()
        self.watch()
        self.assertEqual(old_issue, expected)
        self.assertEqual(len(self.api.issues), 2)
        self.assertEqual(self.api.issues[1]["labels"], ["confirmed"])

    def test_equal_and_newer_leave_open_issue_alone(self):
        self.watch()
        self.api.release = self.api.stable("0.99.0")
        for version in ("0.99.0", "0.100.0"):
            with self.subTest(version=version):
                self.set_catalog(version)
                self.api.calls.clear()
                self.watch()
                self.assertEqual(self.api.calls, [("GET", watcher.LATEST, None)])
        self.assertEqual(len(self.api.writes), 1)
        self.assertEqual(self.api.issues[0]["state"], "open")

    def test_ignores_unrelated_issues_and_finds_tracker_on_next_page(self):
        self.api.issues = [
            {
                "number": number,
                "state": "open",
                "title": "Update the Codex catalog client version",
                "labels": ["confirmed"],
                "user": {"login": "human" if number == 1 else watcher.BOT},
                "body": watcher.MARKER if number == 1 else "Unrelated bot Issue",
            }
            for number in range(1, 101)
        ]
        self.watch()
        self.watch()
        self.assertEqual(len(self.api.writes), 1)
        self.assertEqual(self.api.issues[0]["body"], watcher.MARKER)

    def test_rejects_unreliable_release_data(self):
        for release in (
            None,
            {},
            self.api.stable("0.174.0-nightly"),
            self.api.stable("0.174.0-alpha.1"),
            self.api.stable("0.174.0-beta.1"),
            self.api.stable("0.174.0-rc.1"),
            dict(self.api.stable("0.174.0"), prerelease=True),
            dict(self.api.stable("0.174.0"), draft=True),
        ):
            with self.subTest(release=release):
                self.api.release = release
                self.api.calls.clear()
                with self.assertRaisesRegex(watcher.WatchError, "release"):
                    self.watch()
                self.assertEqual(self.api.calls, [("GET", watcher.LATEST, None)])
        self.assertEqual(self.api.writes, [])

    def test_catalog_read_and_parse_failures_stop_before_api(self):
        self.set_catalog("unparseable")
        with self.assertRaisesRegex(watcher.WatchError, "cannot parse catalogClientVersion"):
            self.watch()
        self.catalog.unlink()
        with self.assertRaisesRegex(watcher.WatchError, "read .*catalog.go"):
            self.watch()
        self.assertEqual(self.api.calls, [])

    def test_upstream_timeout_reports_query_failure(self):
        with patch("urllib.request.OpenerDirector.open", side_effect=TimeoutError):
            with self.assertRaisesRegex(watcher.WatchError, f"GET {watcher.LATEST}"):
                watcher.watch("fake", catalog=self.catalog)

    def test_create_failure_is_reported_and_can_be_retried(self):
        self.api.fail_method = "POST"
        with self.assertRaisesRegex(watcher.WatchError, "synthetic POST failure"):
            self.watch()
        self.assertEqual(self.api.issues, [])
        self.api.fail_method = None
        self.watch()
        self.assertEqual(len(self.api.issues), 1)

    def test_update_failure_keeps_previous_body(self):
        self.watch()
        previous = self.api.issues[0]["body"]
        self.api.release = self.api.stable("0.174.0")
        self.api.fail_method = "PATCH"
        with self.assertRaisesRegex(watcher.WatchError, "synthetic PATCH failure"):
            self.watch()
        self.assertEqual(self.api.issues[0]["body"], previous)


if __name__ == "__main__":
    unittest.main()
