"""The incident brief every LLM contestant here starts from. Standard library only,
so contestants that don't use the Anthropic SDK can share it."""

from __future__ import annotations

from typing import Any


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
