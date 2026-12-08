"""Tests for gitlint.py. Run by `make test`."""

import os
import subprocess
import tempfile
import unittest

import gitlint

BODY = "\n\nWhy the change was needed.\n\nCo-Authored-By: Someone <a@b.c>\n"


class MessageTest(unittest.TestCase):
    def test_accepts_conventional_subjects(self):
        for subject in [
            "fix(runner): fail on step kinds the runner does not handle",
            "feat: add a retry storm scenario",
            "refactor(record)!: give contestant statuses one type",
            "docs(protocol): explain the deadline field",
        ]:
            with self.subTest(subject):
                self.assertEqual(gitlint.check_message(subject + BODY), [])

    def test_rejects_bad_subjects(self):
        for subject, why in [
            ("Fix the runner", "type"),
            ("fixed(runner): something", "type"),
            ("feature: add a thing", "type"),
            ("fix(Runner): uppercase scope", "type"),
            ("fix:missing space", "type"),
            ("fix: ", "type"),
            ("fix: ends with a period.", "period"),
            ("fix: " + "x" * 70, "characters"),
        ]:
            with self.subTest(subject):
                problems = gitlint.check_message(subject + BODY)
                self.assertTrue(any(why in p for p in problems), problems)

    def test_body_needs_a_blank_line(self):
        problems = gitlint.check_message("fix: something\nbody right away\n")
        self.assertTrue(any("second line" in p for p in problems), problems)

    def test_ignores_git_comment_lines(self):
        msg = "fix: something\n# Please enter the commit message\n# On branch x\n"
        self.assertEqual(gitlint.check_message(msg), [])

    def test_autosquash_allowed_locally_but_not_on_push(self):
        msg = "fixup! fix: something\n"
        self.assertEqual(gitlint.check_message(msg, allow_autosquash=True), [])
        self.assertTrue(gitlint.check_message(msg))


class BranchTest(unittest.TestCase):
    def test_names(self):
        for name, ok in [
            ("feat/retry-storm-scenario", True),
            ("fix/report-meta", True),
            ("chore/bump-go", True),
            ("main", True),
            ("master", True),
            ("benchmark", False),
            ("feature/thing", False),
            ("feat/Retry-Storm", False),
            ("feat/retry_storm", False),
            ("feat/", False),
            ("feat/a--b", False),
        ]:
            with self.subTest(name):
                self.assertEqual(gitlint.check_branch(name) == [], ok)


class RepoTest(unittest.TestCase):
    """Runs against a real temporary repository."""

    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.cwd = os.getcwd()
        os.chdir(self.dir.name)
        self.addCleanup(os.chdir, self.cwd)
        self.git("init", "-q", "-b", "master")
        self.git("config", "user.email", "t@example.com")
        self.git("config", "user.name", "t")
        self.git("config", "commit.gpgsign", "false")
        self.commit("Initial commit on master")

    def git(self, *args):
        return subprocess.run(["git", *args], check=True, capture_output=True, text=True).stdout.strip()

    def commit(self, msg):
        self.git("commit", "-q", "--allow-empty", "--no-verify", "-m", msg)
        return self.git("rev-parse", "HEAD")

    def test_checks_only_commits_after_the_baseline(self):
        self.git("checkout", "-q", "-b", "feat/x")
        old = self.commit("Old style commit from before the rule")
        good = self.commit("feat: a conventional commit")
        bad = self.commit("Not conventional")
        orig = gitlint.BASELINE
        gitlint.BASELINE = old
        self.addCleanup(setattr, gitlint, "BASELINE", orig)

        self.assertEqual(gitlint.new_commits("HEAD"), [bad, good])
        problems = gitlint.check_commits("HEAD")
        self.assertEqual(len(problems), 1)
        self.assertIn(bad[:7], problems[0])

    def test_pre_push_checks_branch_name_and_commits(self):
        self.git("checkout", "-q", "-b", "wip")
        sha = self.commit("wip")
        problems = gitlint.pre_push(f"refs/heads/wip {sha} refs/heads/wip {'0' * 40}\n")
        self.assertTrue(any("branch 'wip'" in p for p in problems), problems)
        self.assertTrue(any(f"commit {sha[:7]}" in p for p in problems), problems)
        # Deleting a remote branch sends an all-zero local sha: nothing to check.
        self.assertEqual(gitlint.pre_push(f"(delete) {'0' * 40} refs/heads/wip {sha}\n"), [])


if __name__ == "__main__":
    unittest.main()
