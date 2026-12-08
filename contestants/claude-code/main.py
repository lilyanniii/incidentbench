#!/usr/bin/env python3
"""claude-code: Claude Code, headless, as an IncidentBench contestant.

It reads a request on stdin and prints a diagnosis on stdout. It runs
`claude -p` on the user's own Claude login, so a subscription works and no API
key is needed. Standard library only.

Isolation. Claude Code gets no built-in tools (no shell, file, search or web
tools) and no MCP servers, settings, hooks, plugins or skills of the user's.
Its only tools are the reference agent's six read-only ones, served by
mcp_server.py and scoped to the request. It runs from an empty temporary
folder. So it sees what the reference agent sees, and cannot read scenarios/
or results/.

ANTHROPIC_API_KEY is removed from Claude Code's environment. With the key set,
claude -p bills the API instead of using the login.

Environment:
  CLAUDE_CODE_CONTESTANT_MODEL   model alias or ID (default: Claude Code's own default)
  CLAUDE_CODE_CONTESTANT_BIN     the claude executable (default: claude on PATH)
"""

from __future__ import annotations

import json
import os
import signal
import subprocess
import sys
import tempfile
from datetime import datetime, timezone
from typing import Any

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, "..", "reference-agent"))
from reference_agent.brief import build_brief  # noqa: E402  (path set just above)
from reference_agent.tools import TOOL_SPECS, submit_spec  # noqa: E402

SERVER = "incident"

SYSTEM = """You are investigating a production incident in a Kubernetes namespace. Your only tools are read-only ones for Prometheus, Kubernetes objects, events and pod logs, scoped to that namespace. You cannot change anything. When you have reached a conclusion, reply with the diagnosis in the required structured format."""


def log(msg: str) -> None:
    print(msg, file=sys.stderr, flush=True)


def schema(req: dict[str, Any]) -> dict[str, Any]:
    """The diagnosis Claude Code must return: the reference agent's submit_diagnosis input."""
    return submit_spec([c["id"] for c in req["categories"]])["input_schema"]


def command(req: dict[str, Any], mcp_config: str) -> list[str]:
    allowed = ",".join(f"mcp__{SERVER}__{t['name']}" for t in TOOL_SPECS)
    cmd = [
        os.getenv("CLAUDE_CODE_CONTESTANT_BIN", "claude"), "-p", build_brief(req),
        "--output-format", "json",
        "--json-schema", json.dumps(schema(req)),
        "--append-system-prompt", SYSTEM,
        "--tools", "",                       # no built-in tools at all
        "--mcp-config", mcp_config, "--strict-mcp-config",
        "--allowedTools", allowed, "--permission-mode", "dontAsk",
        "--setting-sources", "",             # none of the user's settings, hooks or plugins
        "--disable-slash-commands",          # no skills
        "--no-session-persistence",
    ]
    if model := os.getenv("CLAUDE_CODE_CONTESTANT_MODEL"):
        cmd += ["--model", model]
    return cmd


def seconds_left(req: dict[str, Any], margin: float = 15) -> float:
    deadline = datetime.fromisoformat(req["deadline"].replace("Z", "+00:00"))
    return max(30.0, (deadline - datetime.now(timezone.utc)).total_seconds() - margin)


def diagnosis(result: dict[str, Any]) -> dict[str, Any]:
    """Turn `claude -p --output-format json` output into a protocol diagnosis."""
    if result.get("is_error"):
        raise RuntimeError(f"claude reported an error: {result.get('subtype')}: {str(result.get('result'))[:500]}")
    d = result.get("structured_output")
    if d is None:  # fall back to a JSON document in the final text
        try:
            d = json.loads(result.get("result") or "null")
        except json.JSONDecodeError:
            d = None
    if not isinstance(d, dict):
        raise RuntimeError("claude returned no structured diagnosis")
    u = result.get("usage") or {}
    models = list((result.get("modelUsage") or {}).keys())
    return {
        "root_cause": {"category": d["category"], "component": d["component"], "description": d["description"]},
        "summary": d["summary"],
        "confidence": max(0.0, min(1.0, float(d["confidence"]))),
        "evidence": d.get("evidence", []),
        "remediation": d.get("remediation", []),
        "usage": {
            "input_tokens": sum(u.get(k) or 0 for k in ("input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens")),
            "output_tokens": u.get("output_tokens") or 0,
            # What the same tokens would cost on the API; a subscription is not billed per token.
            "cost_usd": result.get("total_cost_usd"),
            "steps": result.get("num_turns"),
            "model": "claude-code/" + ("+".join(models) or "default"),
        },
    }


def main() -> None:
    # The runner stops a slow contestant with SIGTERM. Exit normally on it, so
    # the temporary folder holding the request is removed.
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(143))
    req = json.load(sys.stdin)
    with tempfile.TemporaryDirectory(prefix="incident-") as work:
        req_path = os.path.join(work, "request.json")
        with open(req_path, "w") as f:
            json.dump(req, f)
        cfg_path = os.path.join(work, "mcp.json")
        with open(cfg_path, "w") as f:
            json.dump({"mcpServers": {SERVER: {
                "command": sys.executable, "args": [os.path.join(HERE, "mcp_server.py"), req_path],
            }}}, f)
        empty = os.path.join(work, "cwd")
        os.mkdir(empty)
        limit = seconds_left(req)
        log(f"running claude -p with only the {len(TOOL_SPECS)} read-only tools, {limit:.0f}s limit")
        env = {k: v for k, v in os.environ.items() if k != "ANTHROPIC_API_KEY"}
        r = subprocess.run(command(req, cfg_path), cwd=empty, env=env, capture_output=True, text=True,
                           timeout=limit, stdin=subprocess.DEVNULL)
    if r.stderr:
        log(r.stderr.strip()[-4000:])
    if r.returncode != 0 and not r.stdout.strip():
        raise RuntimeError(f"claude exited {r.returncode}")
    lines = r.stdout.strip().splitlines()
    if not lines:
        raise RuntimeError(f"claude exited {r.returncode} with no output")
    result = json.loads(lines[-1])
    d = diagnosis(result)
    log(f"done in {d['usage']['steps']} turns, {result.get('duration_ms', 0) / 1000:.0f}s, model {d['usage']['model']}")
    json.dump(d, sys.stdout)


if __name__ == "__main__":
    main()
