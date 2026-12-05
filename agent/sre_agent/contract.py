"""The boundary between the plumbing (Claude Code's tasks) and the agent logic (yours).

The server builds an InvestigationRequest and calls your functions in investigator.py.
Everything on this side of the line (triggers, storage, dashboard) depends only on
the shapes described here and in agent/CONTRACT.md.
"""

from __future__ import annotations

from dataclasses import dataclass, field
from datetime import datetime
from typing import Any, Literal


@dataclass(frozen=True)
class InvestigationRequest:
    incident_id: int
    window_start: datetime          # UTC, timezone-aware
    window_end: datetime            # UTC, timezone-aware
    source: Literal["alertmanager", "manual"]
    # What triggered this: firing alerts (labels + annotations) or a manual note.
    # Alerts describe SYMPTOMS (e.g. "p99 latency high"), never the cause.
    trigger: dict[str, Any] = field(default_factory=dict)
