"""Tests for the read-only tools. Standard library only, so make test always runs
them, with or without the reference agent's virtualenv."""

import json
import unittest
from types import SimpleNamespace as NS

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
        for value in ("--all-namespaces", "--namespace=kube-system", "--context=other", "-A", "x --all-namespaces"):
            with self.assertRaises(ValueError):
                t.call("get_resources", {"kind": "pods", "name": value})
            with self.assertRaises(ValueError):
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
