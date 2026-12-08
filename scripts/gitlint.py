#!/usr/bin/env python3
"""Check commit messages and branch names against the repo's conventions.

Commits follow Conventional Commits:

    <type>(<optional scope>): <summary>

    <optional body, after one blank line>

Branches are named <type>/<kebab-case-description>, for example
feat/retry-storm-scenario. main and master are exempt.

Usage:
    gitlint.py msg <file>     check one message (the commit-msg hook)
    gitlint.py branch         check the current branch's name and new commits
    gitlint.py pre-push       check what `git push` sends (the pre-push hook)

`make hooks` installs the hooks, and `make test` runs `gitlint.py branch`.
Standard library only.
"""

from __future__ import annotations

import re
import subprocess
import sys

TYPES = ("feat", "fix", "refactor", "perf", "docs", "test", "build", "ci", "chore", "revert")
MAX_SUBJECT = 72

SUBJECT_RE = re.compile(rf"^(?:{'|'.join(TYPES)})(?:\([a-z0-9][a-z0-9-]*\))?!?: \S")
BRANCH_RE = re.compile(rf"^(?:{'|'.join(TYPES)})/[a-z0-9]+(?:-[a-z0-9]+)*$")

# Branches that keep their names: the trunk, and one branch created before this rule.
EXEMPT_BRANCHES = {"main", "master", "milestone-2"}
TRUNKS = ("main", "master")
# The last commit made before this rule. It and its ancestors are not checked.
BASELINE = "3435de00e2c9d400cc2d7d46aa1ee5842d41dcd5"
# Autosquash prefixes. A local commit may carry one; a pushed commit may not.
AUTOSQUASH = ("fixup! ", "squash! ", "amend! ")


def check_message(msg: str, allow_autosquash: bool = False) -> list[str]:
    """Return what is wrong with a commit message, or [] if nothing is."""
    lines = [l for l in msg.splitlines() if not l.startswith("#")]  # git strips # lines
    while lines and not lines[0].strip():
        lines.pop(0)
    if not lines:
        return ["the message is empty"]
    subject = lines[0]
    if subject.startswith(AUTOSQUASH):
        if allow_autosquash:
            return []
        return [f"{subject!r}: squash fixup!/squash!/amend! commits before pushing (git rebase -i --autosquash)"]

    problems = []
    if not SUBJECT_RE.match(subject):
        problems.append(
            f"{subject!r}: the subject must look like '<type>(<scope>): <summary>' or '<type>: <summary>', "
            f"with type one of {', '.join(TYPES)} and a lowercase-kebab scope"
        )
    if len(subject) > MAX_SUBJECT:
        problems.append(f"{subject!r}: the subject is {len(subject)} characters; the limit is {MAX_SUBJECT}")
    if subject.rstrip().endswith("."):
        problems.append(f"{subject!r}: the subject must not end with a period")
    if len(lines) > 1 and lines[1].strip():
        problems.append("the second line must be blank, to separate the subject from the body")
    return problems


def check_branch(name: str) -> list[str]:
    if name in EXEMPT_BRANCHES or BRANCH_RE.match(name):
        return []
    return [
        f"branch {name!r}: name it <type>/<kebab-case-description>, e.g. feat/retry-storm-scenario, "
        f"with type one of {', '.join(TYPES)}"
    ]


# ---------- git ----------


def git(*args: str) -> str:
    return subprocess.run(["git", *args], capture_output=True, text=True, check=True).stdout


def ref_exists(ref: str) -> bool:
    return subprocess.run(["git", "rev-parse", "--verify", "--quiet", ref + "^{commit}"],
                          capture_output=True).returncode == 0


def new_commits(tip: str) -> list[str]:
    """Commits reachable from tip that are not on a trunk and not before BASELINE."""
    excluded = [f"^{r}" for r in (*TRUNKS, BASELINE) if ref_exists(r)]
    out = git("rev-list", "--no-merges", tip, *excluded)
    return out.split()


def check_commits(tip: str) -> list[str]:
    problems = []
    for sha in new_commits(tip):
        for p in check_message(git("log", "-1", "--format=%B", sha)):
            problems.append(f"commit {sha[:7]}: {p}")
    return problems


def current_branch() -> str | None:
    name = git("rev-parse", "--abbrev-ref", "HEAD").strip()
    return None if name == "HEAD" else name  # detached HEAD has no name to check


def pre_push(stdin: str) -> list[str]:
    """Check each ref git is about to push. stdin is git's pre-push input."""
    problems = []
    for line in stdin.splitlines():
        parts = line.split()
        if len(parts) != 4:
            continue
        local_ref, local_sha = parts[0], parts[1]
        if set(local_sha) == {"0"}:  # deleting a remote branch
            continue
        if local_ref.startswith("refs/heads/"):
            problems += check_branch(local_ref.removeprefix("refs/heads/"))
        problems += check_commits(local_sha)
    return problems


def main(argv: list[str]) -> int:
    mode = argv[1] if len(argv) > 1 else ""
    if mode == "msg" and len(argv) == 3:
        with open(argv[2], encoding="utf-8") as f:
            problems = check_message(f.read(), allow_autosquash=True)
    elif mode == "branch":
        name = current_branch()
        problems = (check_branch(name) if name else []) + check_commits("HEAD")
    elif mode == "pre-push":
        problems = pre_push(sys.stdin.read())
    else:
        print(__doc__, file=sys.stderr)
        return 2
    for p in problems:
        print(f"gitlint: {p}", file=sys.stderr)
    if problems:
        print("gitlint: see the convention at the top of scripts/gitlint.py", file=sys.stderr)
    return 1 if problems else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
