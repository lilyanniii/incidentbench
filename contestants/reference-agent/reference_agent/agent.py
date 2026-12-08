"""The reference agent's tool-use loop (Claude, Messages API, manual loop).

A manual loop rather than the SDK's tool runner, because the benchmark needs
control the runner doesn't give: a hard step budget, a forced wrap-up message
when the budget runs low, and the final answer captured from a dedicated
submit_diagnosis tool rather than free text.
"""

from __future__ import annotations

import json
import os
import sys
from typing import Any

import anthropic

from .tools import TOOL_SPECS, Tools, submit_spec

MODEL = os.getenv("REFERENCE_AGENT_MODEL", "claude-opus-5-5")
EFFORT = os.getenv("REFERENCE_AGENT_EFFORT", "high")
MAX_STEPS = int(os.getenv("REFERENCE_AGENT_MAX_STEPS", "30"))

# USD per million tokens: input, output, cache read, cache write (5-minute TTL).
PRICES = {
    "claude-opus-5-5": (4.00, 20.00, 0.20, 5.00),
    "claude-sonnet-5-5": (2.00, 10.00, 0.10, 2.50),
    "claude-haiku-5-5": (0.10, 0.50, 0.01, 0.125),
}

SYSTEM = """You are an on-call SRE investigating a production incident in a Kubernetes namespace. You have read-only tools for Prometheus, Kubernetes objects, events and pod logs. You cannot change anything.

Work like an experienced engineer:
- Establish the timeline first: when did the symptom start, and what did the system look like just before? The incident window starts several minutes before the fault, so it includes a healthy baseline.
- Ask what changed shortly before onset: object writes (recent_writes on ConfigMaps, Secrets, Services, Deployments), config reloads or rollouts in logs, events. Most real outages start with a change.
- Locate the fault along the request path. Compare the client's view of a dependency with the dependency's own metrics; a gap between them points at the network, DNS, TLS or service discovery rather than the dependency itself.
- Read the actual error messages in logs, including previous containers of crashed pods. They often name the mechanism directly.
- A signal that moves in many failure modes (latency, queue depth) is not evidence of a cause on its own.
- An alert is not proof that something is wrong. If the window looks healthy, say no_fault.

Be efficient: prefer aggregated PromQL, filter logs with grep, and stop once the evidence is conclusive. Finish by calling submit_diagnosis exactly once. Cite evidence you actually observed, with the exact PromQL for metric evidence."""


def build_brief(req: dict[str, Any]) -> str:
    env, trig = req["environment"], req["trigger"]
    workloads = "\n".join(f"- {w['kind']} {w['name']} (role: {w['role']}, selector {w['selector']})" for w in env["workloads"])
    cats = "\n".join(f"- {c['id']}: {c['description']}" for c in req["categories"])
    return f"""Alert {trig['alertname']} ({trig.get('severity', '')}) fired at {trig['fired_at']}:
{trig['summary']}

Namespace: {env['namespace']}
About the system: {env.get('description', '')}
Workloads:
{workloads}

Investigate the window {req['window']['start']} to {req['window']['end']}. The incident may still be ongoing; you have until {req['deadline']}.

Pick the root-cause category from this list:
{cats}"""


class Agent:
    def __init__(self, req: dict[str, Any], client: anthropic.Anthropic | None = None, tools: Tools | None = None):
        self.req = req
        self.client = client or anthropic.Anthropic()
        self.tools = tools or Tools(req)
        self.tool_specs = [{**t, "strict": True} for t in TOOL_SPECS] + [
            {**submit_spec([c["id"] for c in req["categories"]]), "strict": True}
        ]
        self.usage = {"input_tokens": 0, "output_tokens": 0, "cache_read": 0, "cache_write": 0}
        self.steps = 0

    def log(self, msg: str) -> None:
        print(msg, file=sys.stderr, flush=True)

    def _create(self, messages: list) -> Any:
        resp = self.client.beta.messages.create(
            model=MODEL,
            max_tokens=16000,
            system=SYSTEM,
            tools=self.tool_specs,
            messages=messages,
            thinking={"type": "adaptive"},
            output_config={"effort": EFFORT},
            cache_control={"type": "ephemeral"},
            betas=["server-side-fallback-2026-07-01"],
            fallbacks="default",
        )
        u = resp.usage
        self.usage["input_tokens"] += u.input_tokens or 0
        self.usage["output_tokens"] += u.output_tokens or 0
        self.usage["cache_read"] += getattr(u, "cache_read_input_tokens", 0) or 0
        self.usage["cache_write"] += getattr(u, "cache_creation_input_tokens", 0) or 0
        return resp

    def run(self) -> dict[str, Any]:
        messages: list[dict[str, Any]] = [{"role": "user", "content": build_brief(self.req)}]
        nudged = False
        while self.steps < MAX_STEPS + 2:
            self.steps += 1
            resp = self._create(messages)
            if resp.stop_reason == "refusal":
                raise RuntimeError(f"model declined the request: {getattr(resp, 'stop_details', None)}")
            messages.append({"role": "assistant", "content": resp.content})
            calls = [b for b in resp.content if b.type == "tool_use"]
            for b in calls:
                if b.name == "submit_diagnosis":
                    return self._diagnosis(b.input)
            if not calls:
                if nudged:
                    raise RuntimeError("model stopped without calling submit_diagnosis")
                nudged = True
                messages.append({"role": "user", "content": "Call submit_diagnosis with your conclusion now."})
                continue
            results = []
            for b in calls:
                self.log(f"step {self.steps}: {b.name} {json.dumps(b.input)[:200]}")
                try:
                    out, err = self.tools.call(b.name, b.input), False
                except Exception as e:  # tool errors go back to the model, not up the stack
                    out, err = f"{type(e).__name__}: {e}", True
                results.append({"type": "tool_result", "tool_use_id": b.id, "content": out, "is_error": err})
            messages.append({"role": "user", "content": results})
            if self.steps >= MAX_STEPS:
                messages.append({"role": "system", "content": "Step budget exhausted. Call submit_diagnosis now with your best conclusion."})
        raise RuntimeError("step budget exhausted without a diagnosis")

    def _diagnosis(self, d: dict[str, Any]) -> dict[str, Any]:
        price = PRICES.get(MODEL)
        cost = None
        if price:
            u = self.usage
            cost = (u["input_tokens"] * price[0] + u["output_tokens"] * price[1]
                    + u["cache_read"] * price[2] + u["cache_write"] * price[3]) / 1e6
        return {
            "root_cause": {"category": d["category"], "component": d["component"], "description": d["description"]},
            "summary": d["summary"],
            "confidence": max(0.0, min(1.0, float(d["confidence"]))),
            "evidence": d["evidence"],
            "remediation": d["remediation"],
            "usage": {
                "input_tokens": self.usage["input_tokens"] + self.usage["cache_read"] + self.usage["cache_write"],
                "output_tokens": self.usage["output_tokens"],
                "cost_usd": round(cost, 4) if cost is not None else None,
                "steps": self.steps,
                "model": MODEL,
            },
        }
