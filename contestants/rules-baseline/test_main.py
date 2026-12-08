"""Offline tests for the rules baseline: kubectl is replaced with canned output."""

import json
import unittest

import main

REQ = {
    "window": {"start": "2026-01-01T00:00:00Z", "end": "2026-01-01T00:10:00Z"},
    "environment": {
        "kube_context": "x", "namespace": "ns",
        "workloads": [{"name": "api", "role": "service"}, {"name": "db", "role": "dependency"}],
    },
}


def pod(name, restarts=0, waiting=None):
    st = {"restartCount": restarts, "state": {"waiting": {"reason": waiting}} if waiting else {"running": {}}}
    return {"metadata": {"name": name}, "status": {"containerStatuses": [st]}}


def fake(pods, logs=None, prev=None, endpoints=None, services=("api", "db")):
    def kubectl(req, *args):
        if args[:2] == ("get", "pods"):
            return json.dumps({"items": pods})
        if args[0] == "logs":
            name = args[1]
            return "\n".join((prev if "--previous" in args else logs or {}).get(name, []))
        if args[:2] == ("get", "endpointslices"):
            svc = args[-3].split("=")[1]
            return json.dumps({"items": (endpoints or {}).get(svc, [{"endpoints": [{"conditions": {"ready": True}}]}])})
        if args[:2] == ("get", "service"):
            return f"service/{args[2]}" if args[2] in services else ""
        return ""
    main.kubectl = kubectl


class RulesTest(unittest.TestCase):
    def test_dns_signature_blames_the_named_dependency(self):
        fake([pod("api-1-a")], logs={"api-1-a": ["t level=ERROR msg=call to db failed: [Errno -2] Name or service not known"]})
        d = main.diagnose(REQ)
        self.assertEqual((d["root_cause"]["category"], d["root_cause"]["component"]), ("dns_failure", "db"))

    def test_crashloop_with_config_error_is_config_change(self):
        fake([pod("api-1-a", 5, "CrashLoopBackOff")], prev={"api-1-a": ["level=CRITICAL unhandled error applying policy.json; exiting"]})
        d = main.diagnose(REQ)
        self.assertEqual((d["root_cause"]["category"], d["root_cause"]["component"]), ("config_change", "api"))

    def test_refused_with_empty_endpoints_is_service_discovery(self):
        fake([pod("api-1-a")], logs={"api-1-a": ["level=ERROR db: [Errno 111] Connection refused"]},
             endpoints={"db": [{"endpoints": []}]})
        self.assertEqual(main.diagnose(REQ)["root_cause"]["category"], "service_discovery")

    def test_quiet_window_is_no_fault(self):
        fake([pod("api-1-a"), pod("db-1-b")], logs={"api-1-a": ["level=INFO all good"]})
        self.assertEqual(main.diagnose(REQ)["root_cause"]["category"], "no_fault")


if __name__ == "__main__":
    unittest.main()
