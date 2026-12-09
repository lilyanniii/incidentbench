"""Offline tests: a scripted fake client and fake tools, no network or API key."""

import json
import unittest
from types import SimpleNamespace as NS

from reference_agent.agent import Agent, build_brief
from reference_agent.tools import Tools

REQ = {
    "protocol_version": "1",
    "incident_id": "inc-1",
    "window": {"start": "2026-01-01T00:00:00Z", "end": "2026-01-01T00:10:00Z"},
    "trigger": {"alertname": "HighErrorRate", "severity": "critical", "summary": "errors", "fired_at": "2026-01-01T00:10:00Z"},
    "environment": {
        "kube_context": "kind-x", "namespace": "ns", "prometheus_url": "http://prom:9090",
        "workloads": [{"kind": "Deployment", "name": "api", "role": "service", "selector": "app=api"}],
    },
    "categories": [{"id": "dns_failure", "description": "d"}, {"id": "no_fault", "description": "n"}],
    "deadline": "2026-01-01T00:20:00Z",
}


def usage():
    return NS(input_tokens=100, output_tokens=50, cache_read_input_tokens=0, cache_creation_input_tokens=0)


class FakeClient:
    def __init__(self, turns):
        self.turns = list(turns)
        self.requests = []
        self.beta = NS(messages=NS(create=self.create))

    def create(self, **kw):
        self.requests.append(kw)
        return self.turns.pop(0)


class FakeTools:
    def __init__(self):
        self.calls = []

    def call(self, name, args):
        self.calls.append((name, args))
        return "ok"


def tool_use(id_, name, inp):
    return NS(type="tool_use", id=id_, name=name, input=inp)


SUBMIT = {
    "category": "dns_failure", "component": "db", "description": "db name does not resolve",
    "summary": "DNS", "confidence": 0.9, "evidence": [], "remediation": [],
}


class AgentTest(unittest.TestCase):
    def test_loop_runs_tools_then_submits(self):
        client = FakeClient([
            NS(stop_reason="tool_use", usage=usage(), content=[tool_use("t1", "get_events", {"since": None})]),
            NS(stop_reason="tool_use", usage=usage(), content=[tool_use("t2", "submit_diagnosis", SUBMIT)]),
        ])
        tools = FakeTools()
        d = Agent(REQ, client=client, tools=tools).run()
        self.assertEqual(d["root_cause"]["category"], "dns_failure")
        self.assertEqual(tools.calls, [("get_events", {"since": None})])
        self.assertEqual(d["usage"]["steps"], 2)
        # the tool result went back in a user message with the matching id
        msgs = client.requests[1]["messages"]  # user brief, assistant tool_use, user tool_result, ...
        self.assertEqual(msgs[2]["role"], "user")
        self.assertEqual(msgs[2]["content"][0]["tool_use_id"], "t1")

    def test_nudges_once_when_model_stops_without_submitting(self):
        client = FakeClient([
            NS(stop_reason="end_turn", usage=usage(), content=[NS(type="text", text="I think it's DNS")]),
            NS(stop_reason="tool_use", usage=usage(), content=[tool_use("t1", "submit_diagnosis", SUBMIT)]),
        ])
        d = Agent(REQ, client=client, tools=FakeTools()).run()
        self.assertEqual(d["root_cause"]["component"], "db")

    def test_submit_enum_comes_from_request(self):
        a = Agent(REQ, client=FakeClient([]), tools=FakeTools())
        submit = [t for t in a.tool_specs if t["name"] == "submit_diagnosis"][0]
        self.assertEqual(submit["input_schema"]["properties"]["category"]["enum"], ["dns_failure", "no_fault"])

    def test_brief_lists_workloads_and_categories(self):
        b = build_brief(REQ)
        self.assertIn("Deployment api", b)
        self.assertIn("dns_failure", b)


class ToolsTest(unittest.TestCase):
    def test_kubectl_is_read_only(self):
        t = Tools(REQ, run=lambda *a, **k: None)
        with self.assertRaises(PermissionError):
            t._kubectl("delete", "pod", "x")

    def test_names_cannot_widen_the_kubectl_scope(self):
        calls = []

        def run(cmd, **k):
            calls.append(cmd)
            return NS(returncode=0, stdout='{"items": []}', stderr="")

        t = Tools(REQ, run=run)
        for value in ("--all-namespaces", "--namespace=chaos-mesh", "--context=other", "-A", "x --all-namespaces"):
            t.call("get_resources", {"kind": "pods", "name": value})
            t.call("get_logs", {"pod": value, "previous": True, "since": None, "until": None, "grep": None, "tail": None})
        self.assertEqual(calls, [], "a flag-shaped name reached kubectl")

        t.call("get_resources", {"kind": "pods", "name": "inference-api-7d9f.x-1"})
        self.assertIn("inference-api-7d9f.x-1", calls[-1])

    def test_secret_values_are_never_returned(self):
        secret = {"items": [{"metadata": {"name": "s"}, "type": "Opaque", "data": {"password": "aHVudGVyMg=="}}]}
        run = lambda cmd, **k: NS(returncode=0, stdout=json.dumps(secret), stderr="")
        out = Tools(REQ, run=run).call("get_resources", {"kind": "secrets", "name": None})
        self.assertIn("password", out)
        self.assertNotIn("aHVudGVyMg==", out)


if __name__ == "__main__":
    unittest.main()
