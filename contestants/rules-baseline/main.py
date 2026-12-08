#!/usr/bin/env python3
"""rules-baseline: a no-LLM contestant built from fixed on-call heuristics.

It reads an IncidentBench request on stdin and prints a diagnosis on stdout.
Standard library only; it shells out to kubectl (read-only verbs) and knows no
workload, namespace or metric names beyond what the request provides.

Why it exists: an LLM agent should be compared with something cheap. If a
few rules over pod state, endpoints and log lines score as well as your agent,
the agent is not earning its cost.

The rules, in order:
  1. Pods in CrashLoopBackOff: a config/content error in their last logs means
     config_change, otherwise pod_failure.
  2. Error lines in the logs of the workloads, matched against well-known
     signatures (DNS, TLS, refused, timeout), attributed to the workload whose
     hostname appears in the line.
  3. A Service with no ready endpoints while its pods run: service_discovery.
  4. A runtime config reload shortly before errors: config_change.
  5. Otherwise: no_fault.
"""

from __future__ import annotations

import json
import re
import subprocess
import sys
from collections import Counter
from datetime import datetime

SIGNATURES = [
    # (category, regex over an error log line)
    ("certificate_expired", re.compile(r"certificate has expired|CERTIFICATE_VERIFY_FAILED|x509: certificate", re.I)),
    ("dns_failure", re.compile(r"Name or service not known|no such host|NXDOMAIN|Temporary failure in name resolution", re.I)),
    ("service_discovery", re.compile(r"Connection refused|ECONNREFUSED", re.I)),
    ("network_partition", re.compile(r"ConnectTimeout|connect timed out|i/o timeout", re.I)),
    ("network_degradation", re.compile(r"ReadTimeout|read timed out|connection reset", re.I)),
]
CONFIG_ERROR = re.compile(r"(config|polic|\.json|\.ya?ml|rule|feature).*(error|invalid|exiting|fail)|Traceback", re.I)
CONFIG_RELOAD = re.compile(r"config(uration)? (change|reload)|reloaded|applied with errors", re.I)
ERROR_LINE = re.compile(r"level=(ERROR|CRITICAL)|\bERROR\b|\berror\b|Exception|failed", re.I)


def kubectl(req: dict, *args: str) -> str:
    env = req["environment"]
    cmd = ["kubectl", "--context", env["kube_context"], "-n", env["namespace"], *args]
    r = subprocess.run(cmd, capture_output=True, text=True, timeout=60)
    return r.stdout if r.returncode == 0 else ""


def kjson(req: dict, *args: str) -> dict:
    out = kubectl(req, *args, "-o", "json")
    return json.loads(out) if out else {"items": []}


def logs(req: dict, pod: str, previous: bool = False) -> list[str]:
    args = ["logs", pod, "--all-containers", "--timestamps", "--tail", "2000"]
    if previous:
        args.append("--previous")
    else:
        args += ["--since-time", req["window"]["start"]]
    return kubectl(req, *args).splitlines()


def owner(pod_name: str, workloads: list[dict]) -> str | None:
    for w in sorted(workloads, key=lambda w: -len(w["name"])):
        if pod_name.startswith(w["name"] + "-"):
            return w["name"]
    return None


def mentioned(line: str, workloads: list[dict], exclude: str | None) -> str | None:
    for w in workloads:
        if w["name"] != exclude and re.search(rf"\b{re.escape(w['name'])}\b", line):
            return w["name"]
    return None


def diagnose(req: dict) -> dict:
    workloads = req["environment"]["workloads"]
    evidence: list[dict] = []

    def ev(kind: str, obs: str, ts: str = "") -> None:
        evidence.append({"type": kind, "observation": obs[:400], "timestamp": ts})

    def answer(cat: str, comp: str, desc: str, conf: float) -> dict:
        return {
            "root_cause": {"category": cat, "component": comp, "description": desc},
            "summary": desc,
            "confidence": conf,
            "evidence": evidence,
        }

    pods = kjson(req, "get", "pods")["items"]

    # 1. crash loops
    for p in pods:
        name = p["metadata"]["name"]
        for cs in p.get("status", {}).get("containerStatuses", []):
            waiting = (cs.get("state") or {}).get("waiting") or {}
            if "CrashLoop" in waiting.get("reason", "") or cs.get("restartCount", 0) >= 3:
                wl = owner(name, workloads) or name
                prev = logs(req, name, previous=True)
                ev("resource", f"pod {name} restarts={cs.get('restartCount')} waiting={waiting.get('reason', '-')}")
                tail = [l for l in prev[-30:] if l.strip()]
                if any(CONFIG_ERROR.search(l) for l in tail):
                    for l in tail[-3:]:
                        ev("log", f"{name} (previous container): {l}")
                    return answer("config_change", wl, f"{wl} crashes while loading its configuration", 0.6)
                return answer("pod_failure", wl, f"{wl} pods are crash-looping", 0.4)

    # 2. error signatures in logs
    hits: Counter = Counter()
    examples: dict = {}
    reload_seen: dict[str, str] = {}
    for p in pods:
        name = p["metadata"]["name"]
        src = owner(name, workloads)
        if not src:
            continue
        for line in logs(req, name):
            if CONFIG_RELOAD.search(line) and src not in reload_seen:
                reload_seen[src] = line
            if not ERROR_LINE.search(line):
                continue
            for cat, rx in SIGNATURES:
                if rx.search(line):
                    target = mentioned(line, workloads, src) or src
                    hits[(cat, target)] += 1
                    examples.setdefault((cat, target), line)
                    break
    for src, line in reload_seen.items():
        ev("log", f"{src}: {line}")
    if hits:
        (cat, target), n = hits.most_common(1)[0]
        ev("log", f"{n} log lines match {cat}: {examples[(cat, target)]}")
        if cat == "service_discovery" and not empty_endpoints(req, target, ev):
            cat = "dependency_failure"
        return answer(cat, target, f"calls to {target} fail ({cat.replace('_', ' ')})", 0.5)

    # 3. services without endpoints
    for w in workloads:
        if empty_endpoints(req, w["name"], ev):
            return answer("service_discovery", w["name"], f"Service {w['name']} has no ready endpoints", 0.5)

    # 4. a config change with errors but no known signature
    if reload_seen:
        src = next(iter(reload_seen))
        errors = sum(1 for p in pods for l in logs(req, p["metadata"]["name"]) if ERROR_LINE.search(l))
        if errors:
            return answer("config_change", src, f"{src} reloaded its configuration and then started logging errors", 0.4)

    return answer("no_fault", "", "no crash loops, error signatures or missing endpoints in the window", 0.3)


def empty_endpoints(req: dict, service: str, ev) -> bool:
    eps = kjson(req, "get", "endpointslices", "-l", f"kubernetes.io/service-name={service}")["items"]
    svc = kubectl(req, "get", "service", service, "-o", "name")
    if not svc:
        return False
    ready = sum(
        1 for s in eps for e in (s.get("endpoints") or []) if (e.get("conditions") or {}).get("ready", True)
    )
    if ready == 0:
        ev("resource", f"Service {service} exists but has 0 ready endpoints")
        return True
    return False


def main() -> None:
    req = json.load(sys.stdin)
    started = datetime.now()
    d = diagnose(req)
    d["usage"] = {"steps": 1, "model": "none"}
    print(f"rules-baseline finished in {(datetime.now() - started).total_seconds():.1f}s", file=sys.stderr)
    json.dump(d, sys.stdout)


if __name__ == "__main__":
    main()
