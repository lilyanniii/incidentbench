"""Read-only investigation tools for the reference agent.

Every tool is scoped to the namespace, kube context and Prometheus URL in the
request, and every kubectl call goes through an allowlist of read verbs. Tool
output is summarized and capped, because raw Prometheus matrices and pod logs
would flood the model's context: a range query comes back as per-series
statistics plus a short downsampled series, not thousands of points.
"""

from __future__ import annotations

import json
import re
import subprocess
from datetime import datetime, timezone
from typing import Any

import urllib.error
import urllib.parse
import urllib.request

MAX_RESULT_CHARS = 12_000
READ_KINDS = {
    "pods", "deployments", "replicasets", "services", "endpointslices", "configmaps", "secrets",
    "statefulsets", "daemonsets", "jobs", "horizontalpodautoscalers", "networkpolicies", "ingresses",
}
# A Kubernetes object name or resource kind (DNS-1123 subdomain). Only these
# reach kubectl as positional arguments: one shaped like a flag
# (--all-namespaces) would override -n.
OBJECT_NAME = re.compile(r"[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?")


def _ts(s: str | None, default: datetime) -> datetime:
    if not s:
        return default
    return datetime.fromisoformat(s.replace("Z", "+00:00"))


def _iso(d: datetime) -> str:
    return d.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def _cap(text: str, limit: int = MAX_RESULT_CHARS) -> str:
    if len(text) <= limit:
        return text
    return text[:limit] + f"\n... [truncated {len(text) - limit} chars; narrow the query]"


class Tools:
    def __init__(self, request: dict[str, Any], run=subprocess.run):
        env = request["environment"]
        self.namespace: str = env["namespace"]
        self.context: str = env["kube_context"]
        self.prom: str = env["prometheus_url"].rstrip("/")
        self.window_start = _ts(request["window"]["start"], datetime.now(timezone.utc))
        self.window_end = _ts(request["window"]["end"], datetime.now(timezone.utc))
        self._run = run

    # ---------- dispatch ----------

    def call(self, name: str, args: dict[str, Any]) -> str:
        fn = getattr(self, "tool_" + name, None)
        if fn is None:
            raise ValueError(f"unknown tool {name}")
        return _cap(fn(**args))

    # ---------- kubectl ----------

    def _kubectl(self, verb: str, *names: str, flags: tuple[str, ...] = ()) -> str:
        """Runs a read verb on named objects. flags come from this module only."""
        if verb not in {"get", "logs"}:
            raise PermissionError("only read-only kubectl verbs are allowed")
        for n in names:
            if not OBJECT_NAME.fullmatch(n):
                raise ValueError(f"{n!r} is not a Kubernetes name")
        r = self._run(
            ["kubectl", "--context", self.context, "-n", self.namespace, verb, *names, *flags],
            capture_output=True, text=True, timeout=60,
        )
        if r.returncode != 0:
            raise RuntimeError(r.stderr.strip()[:800] or f"kubectl exited {r.returncode}")
        return r.stdout

    def tool_get_resources(self, kind: str, name: str | None) -> str:
        kind = kind.lower().rstrip("s") + "s"
        if kind not in READ_KINDS:
            return f"error: kind must be one of {sorted(READ_KINDS)}"
        doc = json.loads(self._kubectl("get", kind, *([name] if name else []), flags=("-o", "json")))
        items = doc.get("items", [doc])
        return json.dumps([self._summarize(kind, o) for o in items], indent=1, default=str)

    def _summarize(self, kind: str, o: dict) -> dict:
        md = o.get("metadata", {})
        out: dict[str, Any] = {"name": md.get("name"), "created": md.get("creationTimestamp")}
        if md.get("labels"):
            out["labels"] = md["labels"]
        # managedFields shows who last wrote an object and when: the cheapest
        # "what changed recently?" signal Kubernetes offers.
        out["recent_writes"] = [
            {"manager": m.get("manager"), "operation": m.get("operation"), "time": m.get("time")}
            for m in md.get("managedFields", [])
        ]
        spec, status = o.get("spec", {}), o.get("status", {})
        if kind == "pods":
            out["phase"] = status.get("phase")
            out["containers"] = [
                {
                    "name": c.get("name"), "ready": c.get("ready"), "restarts": c.get("restartCount"),
                    "state": c.get("state"), "last_state": c.get("lastState"),
                }
                for c in status.get("containerStatuses", [])
            ]
            out["conditions"] = [{k: c.get(k) for k in ("type", "status", "lastTransitionTime")} for c in status.get("conditions", [])]
        elif kind == "configmaps":
            out["data"] = {k: (v if len(v) < 4000 else v[:4000] + "...[truncated]") for k, v in (o.get("data") or {}).items()}
        elif kind == "secrets":
            out["type"] = o.get("type")
            out["keys"] = sorted((o.get("data") or {}).keys())  # values are never shown
        elif kind == "services":
            out["selector"] = spec.get("selector")
            out["ports"] = spec.get("ports")
            out["cluster_ip"] = spec.get("clusterIP")
        elif kind == "endpointslices":
            out["service"] = md.get("labels", {}).get("kubernetes.io/service-name")
            out["endpoints"] = [
                {"addresses": e.get("addresses"), "ready": (e.get("conditions") or {}).get("ready"), "pod": (e.get("targetRef") or {}).get("name")}
                for e in (o.get("endpoints") or [])
            ]
            out["ports"] = o.get("ports")
        else:
            out["spec"] = {k: v for k, v in spec.items() if k != "template"}
            if "template" in spec:
                tpl = spec["template"]
                out["pod_template"] = {
                    "labels": tpl.get("metadata", {}).get("labels"),
                    "annotations": tpl.get("metadata", {}).get("annotations"),
                    "containers": [
                        {k: c.get(k) for k in ("name", "image", "env", "resources", "volumeMounts")}
                        for c in tpl.get("spec", {}).get("containers", [])
                    ],
                    "volumes": tpl.get("spec", {}).get("volumes"),
                }
            out["status"] = status
        return out

    def tool_get_events(self, since: str | None) -> str:
        start = _ts(since, self.window_start)
        doc = json.loads(self._kubectl("get", "events", flags=("-o", "json")))
        rows = []
        for e in doc.get("items", []):
            t = e.get("lastTimestamp") or e.get("eventTime") or (e.get("metadata") or {}).get("creationTimestamp")
            if not t or _ts(t, start) < start:
                continue
            obj = e.get("involvedObject", {})
            rows.append((t, f"{t} {e.get('type')} {obj.get('kind')}/{obj.get('name')} {e.get('reason')}: {e.get('message')} (x{e.get('count', 1)})"))
        rows.sort()
        return "\n".join(r for _, r in rows) or "no events in this period"

    def tool_get_logs(self, pod: str, previous: bool, since: str | None, until: str | None, grep: str | None, tail: int | None) -> str:
        start, end = _ts(since, self.window_start), _ts(until, self.window_end)
        flags = ["--all-containers", "--timestamps"]
        if previous:
            flags.append("--previous")
        else:
            flags += ["--since-time", _iso(start)]
        lines = self._kubectl("logs", pod, flags=tuple(flags)).splitlines()
        if not previous:
            lines = [l for l in lines if l[:20] <= _iso(end)]
        if grep:
            rx = re.compile(grep, re.I)
            lines = [l for l in lines if rx.search(l)]
        n = tail or 200
        total = len(lines)
        lines = lines[-n:]
        head = f"{total} matching lines" + (f", showing the last {len(lines)}" if total > len(lines) else "")
        return head + "\n" + "\n".join(lines)

    # ---------- prometheus ----------

    def _prom(self, path: str, params: dict) -> dict:
        url = self.prom + path + "?" + urllib.parse.urlencode(params)
        try:
            with urllib.request.urlopen(url, timeout=30) as r:
                body = json.load(r)
        except urllib.error.HTTPError as e:  # Prometheus puts the PromQL error in the body
            body = json.load(e)
        if body.get("status") != "success":
            raise RuntimeError(f"{body.get('errorType')}: {body.get('error')}")
        return body["data"]

    def tool_list_metrics(self, match: str | None) -> str:
        data = self._prom("/api/v1/label/__name__/values", {
            "match[]": f'{{namespace="{self.namespace}"}}',
            "start": self.window_start.timestamp(), "end": self.window_end.timestamp(),
        })
        names = [n for n in data if not match or match.lower() in n.lower()]
        return f"{len(names)} metrics with series in namespace {self.namespace}:\n" + "\n".join(names[:400])

    def tool_query_instant(self, query: str, time: str | None) -> str:
        t = _ts(time, self.window_end)
        data = self._prom("/api/v1/query", {"query": query, "time": t.timestamp()})
        res = data.get("result", [])
        if data.get("resultType") != "vector":
            return json.dumps(res)
        return "\n".join(f"{r['metric']} = {r['value'][1]}" for r in res[:50]) or "empty result"

    def tool_query_range(self, query: str, start: str | None, end: str | None, step_seconds: int | None) -> str:
        s, e = _ts(start, self.window_start), _ts(end, self.window_end)
        step = step_seconds or max(15, int((e - s).total_seconds() / 120))
        data = self._prom("/api/v1/query_range", {"query": query, "start": s.timestamp(), "end": e.timestamp(), "step": step})
        series = data.get("result", [])
        if not series:
            return "empty result (no series matched over this range)"
        out = [f"{len(series)} series, step {step}s, {_iso(s)} .. {_iso(e)}"]
        for sr in series[:15]:
            pts = [(float(t), float(v)) for t, v in sr["values"] if v not in ("NaN", "+Inf", "-Inf")]
            if not pts:
                out.append(f"- {sr['metric']}: all NaN")
                continue
            vals = [v for _, v in pts]
            stride = max(1, len(pts) // 24)
            spark = ", ".join(
                f"{datetime.fromtimestamp(t, timezone.utc).strftime('%H:%M:%S')}={v:.4g}" for t, v in pts[::stride]
            )
            out.append(
                f"- {sr['metric']}\n  n={len(pts)} min={min(vals):.4g} max={max(vals):.4g} "
                f"first={vals[0]:.4g} last={vals[-1]:.4g}\n  series: {spark}"
            )
        if len(series) > 15:
            out.append(f"... {len(series) - 15} more series; aggregate with sum by (...) to see them")
        return "\n".join(out)


def _nullable(t: str, desc: str) -> dict:
    return {"type": [t, "null"], "description": desc}


TOOL_SPECS: list[dict[str, Any]] = [
    {
        "name": "list_metrics",
        "description": "List Prometheus metric names that have series in the target namespace during the incident window. Use this first on an unfamiliar workload.",
        "input_schema": {
            "type": "object",
            "properties": {"match": _nullable("string", "Optional case-insensitive substring filter, e.g. 'latency'.")},
            "required": ["match"], "additionalProperties": False,
        },
    },
    {
        "name": "query_range",
        "description": "Run a PromQL range query. Returns per-series min/max/first/last and a downsampled series. Defaults to the incident window. Keep queries aggregated (sum by, histogram_quantile) to avoid many series.",
        "input_schema": {
            "type": "object",
            "properties": {
                "query": {"type": "string", "description": "PromQL expression."},
                "start": _nullable("string", "RFC3339 start; null for the window start."),
                "end": _nullable("string", "RFC3339 end; null for the window end."),
                "step_seconds": _nullable("integer", "Resolution; null for automatic."),
            },
            "required": ["query", "start", "end", "step_seconds"], "additionalProperties": False,
        },
    },
    {
        "name": "query_instant",
        "description": "Run a PromQL instant query at one time (default: window end).",
        "input_schema": {
            "type": "object",
            "properties": {"query": {"type": "string"}, "time": _nullable("string", "RFC3339 time; null for the window end.")},
            "required": ["query", "time"], "additionalProperties": False,
        },
    },
    {
        "name": "get_resources",
        "description": "Get Kubernetes objects in the target namespace, summarized: pod states and restarts, Service selectors, EndpointSlice members, ConfigMap contents, Secret keys (never values), and recent_writes (who changed the object and when).",
        "input_schema": {
            "type": "object",
            "properties": {
                "kind": {"type": "string", "description": "pods, deployments, replicasets, services, endpointslices, configmaps, secrets, ..."},
                "name": _nullable("string", "Object name, or null for all of that kind."),
            },
            "required": ["kind", "name"], "additionalProperties": False,
        },
    },
    {
        "name": "get_events",
        "description": "Kubernetes events in the target namespace since a time (default: window start), oldest first.",
        "input_schema": {
            "type": "object",
            "properties": {"since": _nullable("string", "RFC3339; null for the window start.")},
            "required": ["since"], "additionalProperties": False,
        },
    },
    {
        "name": "get_logs",
        "description": "Container logs for one pod, with timestamps, limited to a time range (default: the incident window). Use previous=true for the last crashed container. Use grep to filter.",
        "input_schema": {
            "type": "object",
            "properties": {
                "pod": {"type": "string"},
                "previous": {"type": "boolean"},
                "since": _nullable("string", "RFC3339; null for the window start."),
                "until": _nullable("string", "RFC3339; null for the window end."),
                "grep": _nullable("string", "Case-insensitive regex; null for all lines."),
                "tail": _nullable("integer", "Max lines to return (default 200)."),
            },
            "required": ["pod", "previous", "since", "until", "grep", "tail"], "additionalProperties": False,
        },
    },
]


def submit_spec(categories: list[str]) -> dict[str, Any]:
    return {
        "name": "submit_diagnosis",
        "description": "Submit the final diagnosis. Call exactly once, when you are done investigating.",
        "input_schema": {
            "type": "object",
            "properties": {
                "category": {"type": "string", "enum": categories},
                "component": {"type": "string", "description": "Name of the workload or object at fault (empty only for no_fault)."},
                "description": {"type": "string", "description": "The root cause and its mechanism, in two or three sentences."},
                "summary": {"type": "string", "description": "One-sentence headline."},
                "confidence": {"type": "number", "description": "0 to 1."},
                "evidence": {
                    "type": "array",
                    "items": {
                        "type": "object",
                        "properties": {
                            "type": {"type": "string", "enum": ["metric", "log", "event", "resource"]},
                            "query": {"type": "string", "description": "Exact PromQL for metric evidence, else empty."},
                            "observation": {"type": "string"},
                            "timestamp": {"type": "string", "description": "RFC3339, when it was observed."},
                        },
                        "required": ["type", "query", "observation", "timestamp"], "additionalProperties": False,
                    },
                },
                "remediation": {"type": "array", "items": {"type": "string"}},
            },
            "required": ["category", "component", "description", "summary", "confidence", "evidence", "remediation"],
            "additionalProperties": False,
        },
    }
