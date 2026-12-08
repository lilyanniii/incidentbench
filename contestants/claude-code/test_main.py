"""Offline tests for the claude-code contestant. No claude, no cluster: a fake
claude executable stands in for Claude Code and a fake Tools for the cluster."""

import json
import os
import stat
import subprocess
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone

import main
import mcp_server
from reference_agent.tools import TOOL_SPECS

HERE = os.path.dirname(os.path.abspath(__file__))
TOOL_NAMES = [t["name"] for t in TOOL_SPECS]


def request(deadline_minutes: int = 5) -> dict:
    deadline = datetime.now(timezone.utc) + timedelta(minutes=deadline_minutes)
    return {
        "protocol_version": "1",
        "incident_id": "inc-test",
        "window": {"start": "2026-12-07T14:02:00Z", "end": "2026-12-07T14:10:00Z"},
        "trigger": {"alertname": "HighErrorRate", "severity": "critical", "summary": "api is failing", "fired_at": "2026-12-07T14:10:00Z"},
        "environment": {
            "kube_context": "kind-test", "namespace": "ns", "prometheus_url": "http://localhost:9090",
            "description": "api calls db",
            "workloads": [{"kind": "Deployment", "name": "api", "role": "service", "selector": "app=api"}],
        },
        "categories": [{"id": "dns_failure", "description": "names stop resolving"}, {"id": "no_fault", "description": "nothing is wrong"}],
        "deadline": deadline.strftime("%Y-%m-%dT%H:%M:%SZ"),
    }


ANSWER = {
    "category": "dns_failure", "component": "db", "description": "The db Service was deleted.",
    "summary": "api cannot resolve db", "confidence": 1.7,
    "evidence": [{"type": "log", "query": "", "observation": "Name or service not known", "timestamp": "2026-12-07T14:05:09Z"}],
    "remediation": ["Recreate the db Service"],
}


def claude_result(**over) -> dict:
    r = {
        "type": "result", "subtype": "success", "is_error": False, "result": "done",
        "structured_output": ANSWER, "num_turns": 7, "total_cost_usd": 0.42, "duration_ms": 61000,
        "usage": {"input_tokens": 100, "output_tokens": 50, "cache_read_input_tokens": 1000, "cache_creation_input_tokens": 200},
        "modelUsage": {"claude-opus-5-5": {}},
    }
    r.update(over)
    return r


class DiagnosisTest(unittest.TestCase):
    def test_structured_output_becomes_a_valid_diagnosis(self):
        d = main.diagnosis(claude_result())
        self.assertEqual(d["root_cause"], {"category": "dns_failure", "component": "db", "description": "The db Service was deleted."})
        self.assertEqual(d["summary"], "api cannot resolve db")
        self.assertEqual(d["confidence"], 1.0)
        self.assertEqual(d["evidence"], ANSWER["evidence"])
        self.assertEqual(d["remediation"], ["Recreate the db Service"])
        self.assertEqual(d["usage"], {
            "input_tokens": 1300, "output_tokens": 50, "cost_usd": 0.42, "steps": 7, "model": "claude-code/claude-opus-5-5",
        })
        json.dumps(d)  # the runner reads it as JSON

    def test_negative_confidence_is_clamped_to_zero(self):
        d = main.diagnosis(claude_result(structured_output={**ANSWER, "confidence": -0.3}))
        self.assertEqual(d["confidence"], 0.0)

    def test_falls_back_to_json_in_the_final_text(self):
        d = main.diagnosis(claude_result(structured_output=None, result=json.dumps(ANSWER)))
        self.assertEqual(d["root_cause"]["component"], "db")

    def test_claude_error_raises(self):
        with self.assertRaisesRegex(RuntimeError, "error_max_turns"):
            main.diagnosis(claude_result(is_error=True, subtype="error_max_turns"))


def flag_value(cmd: list[str], flag: str) -> str:
    return cmd[cmd.index(flag) + 1]


class IsolationTest(unittest.TestCase):
    """Fair play: Claude Code must see only what the reference agent sees."""

    def setUp(self):
        self.cmd = main.command(request(), "/tmp/mcp.json")

    def test_no_built_in_tools(self):
        self.assertTrue("--tools" in self.cmd, "fair-play breach: Claude Code keeps its shell and file tools")
        self.assertEqual(flag_value(self.cmd, "--tools"), "", "fair-play breach: Claude Code keeps built-in tools")

    def test_only_the_request_scoped_mcp_server(self):
        self.assertEqual(flag_value(self.cmd, "--mcp-config"), "/tmp/mcp.json")
        self.assertTrue("--strict-mcp-config" in self.cmd, "fair-play breach: the user's own MCP servers would load")

    def test_none_of_the_users_settings_or_skills(self):
        self.assertTrue("--setting-sources" in self.cmd, "fair-play breach: the user's settings, hooks and plugins would load")
        self.assertEqual(flag_value(self.cmd, "--setting-sources"), "", "fair-play breach: some user settings would load")
        self.assertTrue("--disable-slash-commands" in self.cmd, "fair-play breach: the user's skills would load")

    def test_only_the_six_read_only_tools_are_allowed(self):
        self.assertEqual(flag_value(self.cmd, "--permission-mode"), "dontAsk",
                         "fair-play breach: tools outside the allowlist would not be denied")
        allowed = flag_value(self.cmd, "--allowedTools").split(",")
        self.assertEqual(len(TOOL_NAMES), 6)
        self.assertCountEqual(allowed, [f"mcp__incident__{n}" for n in TOOL_NAMES],
                              "fair-play breach: the allowlist is not exactly the reference agent's tools")


class SchemaTest(unittest.TestCase):
    def test_category_enum_is_the_requests_categories(self):
        self.assertEqual(main.schema(request())["properties"]["category"]["enum"], ["dns_failure", "no_fault"])


# A stand-in for claude: it checks where and how it was started, starts the MCP
# server from the config it was given, and prints a result line.
FAKE_CLAUDE = """#!{python}
import json, os, subprocess, sys
if os.listdir("."):
    sys.exit("cwd is not empty: %s" % os.listdir("."))
if "ANTHROPIC_API_KEY" in os.environ:
    sys.exit("ANTHROPIC_API_KEY reached claude")
args = sys.argv[1:]
server = json.load(open(args[args.index("--mcp-config") + 1]))["mcpServers"]["incident"]
msgs = [{{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {{}}}},
        {{"jsonrpc": "2.0", "id": 2, "method": "tools/list"}}]
out = subprocess.run([server["command"], *server["args"]], input="".join(json.dumps(m) + "\\n" for m in msgs),
                     capture_output=True, text=True, check=True).stdout
tools = json.loads(out.splitlines()[-1])["result"]["tools"]
if len(tools) != 6:
    sys.exit("MCP server listed %d tools" % len(tools))
print("starting")
print(json.dumps({result}))
"""


class MainTest(unittest.TestCase):
    def test_main_prints_a_diagnosis_from_claude(self):
        with tempfile.TemporaryDirectory() as tmp:
            fake = os.path.join(tmp, "claude")
            with open(fake, "w") as f:
                f.write(FAKE_CLAUDE.format(python=sys.executable, result=repr(claude_result())))
            os.chmod(fake, os.stat(fake).st_mode | stat.S_IEXEC)
            env = {**os.environ, "CLAUDE_CODE_CONTESTANT_BIN": fake, "ANTHROPIC_API_KEY": "sk-test"}
            env.pop("CLAUDE_CODE_CONTESTANT_MODEL", None)
            r = subprocess.run([sys.executable, os.path.join(HERE, "main.py")], input=json.dumps(request()),
                               capture_output=True, text=True, env=env, cwd=tmp, timeout=60)
        self.assertEqual(r.returncode, 0, r.stderr)
        d = json.loads(r.stdout)
        self.assertEqual((d["root_cause"]["category"], d["root_cause"]["component"]), ("dns_failure", "db"))
        self.assertEqual(d["usage"]["model"], "claude-code/claude-opus-5-5")


class FakeTools:
    def __init__(self, error: Exception | None = None):
        self.calls, self.error = [], error

    def call(self, name, args):
        self.calls.append((name, args))
        if self.error:
            raise self.error
        return f"{name} ok"


def rpc(method, params=None, id=1):
    return {"jsonrpc": "2.0", "id": id, "method": method, "params": params or {}}


class McpServerTest(unittest.TestCase):
    def test_initialize_echoes_the_protocol_version(self):
        reply = mcp_server.handle(FakeTools(), rpc("initialize", {"protocolVersion": "2099-01-01"}))
        self.assertEqual(reply["id"], 1)
        self.assertEqual(reply["result"]["protocolVersion"], "2099-01-01")
        self.assertIn("tools", reply["result"]["capabilities"])

    def test_tools_list_returns_the_six_tools(self):
        tools = mcp_server.handle(FakeTools(), rpc("tools/list"))["result"]["tools"]
        self.assertEqual([t["name"] for t in tools], TOOL_NAMES)
        for t in tools:
            self.assertEqual(t["inputSchema"]["type"], "object", t["name"])

    def test_tools_call_fills_omitted_optional_args_with_null(self):
        tools = FakeTools()
        reply = mcp_server.handle(tools, rpc("tools/call", {"name": "get_logs", "arguments": {"pod": "api-1", "previous": False}}))
        self.assertEqual(tools.calls, [("get_logs", {
            "pod": "api-1", "previous": False, "since": None, "until": None, "grep": None, "tail": None,
        })])
        self.assertEqual(reply["result"], {"content": [{"type": "text", "text": "get_logs ok"}], "isError": False})

    def test_tool_failure_goes_back_to_the_model(self):
        reply = mcp_server.handle(FakeTools(RuntimeError("prometheus down")), rpc("tools/call", {"name": "list_metrics", "arguments": {}}))
        self.assertTrue(reply["result"]["isError"])
        self.assertIn("prometheus down", reply["result"]["content"][0]["text"])

    def test_notification_gets_no_reply(self):
        self.assertIsNone(mcp_server.handle(FakeTools(), {"jsonrpc": "2.0", "method": "notifications/initialized"}))

    def test_unknown_method_is_a_json_rpc_error(self):
        reply = mcp_server.handle(FakeTools(), rpc("resources/list", id=9))
        self.assertEqual(reply["id"], 9)
        self.assertEqual(reply["error"]["code"], -32601)
        self.assertNotIn("result", reply)


if __name__ == "__main__":
    unittest.main()
