"""YOUR CODE (tasks 3.2-3.6). Claude Code writes only these signatures.

The server calls investigate() in a worker thread for every incident, then calls
draft_runbook() with the result. Raise any exception to mark the incident as failed;
the message is shown on the dashboard.

See agent/CONTRACT.md for the shape the dashboard and storage expect.
"""

from __future__ import annotations

from typing import Any

from .config import AgentConfig
from .contract import InvestigationRequest


def investigate(config: AgentConfig, request: InvestigationRequest) -> dict[str, Any]:
    """Investigate the time window and return a diagnosis (task 3.4, with 3.2, 3.3 and 3.5).

    Must return a JSON-serialisable dict with at least: summary, root_cause,
    confidence, evidence (list), affected_resources (list). See CONTRACT.md.
    """
    raise NotImplementedError("investigate() is not implemented yet (tasks 3.2-3.5)")


def draft_runbook(config: AgentConfig, diagnosis: dict[str, Any]) -> str:
    """Draft a remediation runbook in Markdown from a diagnosis (task 3.6)."""
    raise NotImplementedError("draft_runbook() is not implemented yet (task 3.6)")
