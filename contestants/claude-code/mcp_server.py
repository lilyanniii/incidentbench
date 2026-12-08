"""The reference agent's read-only tools, served to Claude Code over MCP.

A minimal MCP server on stdin/stdout (newline-delimited JSON-RPC). Its only
argument is the path of the IncidentBench request, which scopes every tool to
the request's namespace, kube context, Prometheus and window, exactly as for
the reference agent. Standard library only.
"""

from __future__ import annotations

import json
import os
import sys
from typing import Any

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "reference-agent"))
from reference_agent.tools import TOOL_SPECS, Tools  # noqa: E402  (path set just above)

SPECS = {t["name"]: t for t in TOOL_SPECS}


def handle(tools: Tools, msg: dict[str, Any]) -> dict[str, Any] | None:
    """Answer one JSON-RPC message, or return None for a notification."""
    method, params = msg.get("method"), msg.get("params") or {}
    if "id" not in msg:
        return None
    if method == "initialize":
        result: dict[str, Any] = {
            "protocolVersion": params.get("protocolVersion", "2025-06-18"),
            "capabilities": {"tools": {}},
            "serverInfo": {"name": "incident", "version": "1"},
        }
    elif method == "tools/list":
        result = {"tools": [
            {"name": t["name"], "description": t["description"], "inputSchema": t["input_schema"]}
            for t in TOOL_SPECS
        ]}
    elif method == "tools/call":
        name, args = params.get("name", ""), dict(params.get("arguments") or {})
        if name in SPECS:  # the tools take every parameter; fill the optional ones with null
            for p in SPECS[name]["input_schema"]["properties"]:
                args.setdefault(p, None)
        try:
            text, is_error = tools.call(name, args), False
        except Exception as e:  # tool errors go back to the model, as in the reference agent
            text, is_error = f"{type(e).__name__}: {e}", True
        result = {"content": [{"type": "text", "text": text}], "isError": is_error}
    elif method == "ping":
        result = {}
    else:
        return {"jsonrpc": "2.0", "id": msg["id"], "error": {"code": -32601, "message": f"unknown method {method}"}}
    return {"jsonrpc": "2.0", "id": msg["id"], "result": result}


def main() -> None:
    with open(sys.argv[1]) as f:
        tools = Tools(json.load(f))
    for line in sys.stdin:
        if not line.strip():
            continue
        reply = handle(tools, json.loads(line))
        if reply is not None:
            print(json.dumps(reply), flush=True)


if __name__ == "__main__":
    main()
