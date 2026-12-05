"""HTTP server: triggers (task 3.8) and the read API the dashboard uses.

Endpoints
  POST /alerts                      Alertmanager webhook (v4 payload)
  POST /investigate                 manual trigger with a time window
  GET  /                            the dashboard (task 3.9): static/index.html
  GET  /incidents, /incidents/{id}  read API the dashboard uses
  POST /incidents/{id}/approve      runbook approved by a human (no automatic action: out of scope)
  POST /incidents/{id}/dismiss
  GET  /healthz

Investigations run one at a time on a single worker thread. Your investigate() makes
blocking network calls (Prometheus, Kubernetes, Claude), so it must not run on the
event loop, and running one at a time caps cost and API rate when alerts pile up.
"""

from __future__ import annotations

import logging
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone
from typing import Any, Callable

from pathlib import Path

from fastapi import FastAPI, HTTPException
from fastapi.responses import FileResponse
from fastapi.middleware.cors import CORSMiddleware
from pydantic import BaseModel, Field, model_validator

from . import investigator
from .config import AgentConfig
from .contract import InvestigationRequest
from .store import IncidentStore

log = logging.getLogger("sre_agent")
DASHBOARD = Path(__file__).parent / "static" / "index.html"

InvestigateFn = Callable[[AgentConfig, InvestigationRequest], dict[str, Any]]
RunbookFn = Callable[[AgentConfig, dict[str, Any]], str]


class ManualInvestigation(BaseModel):
    start: datetime | None = None
    end: datetime | None = None
    lookback_minutes: int | None = Field(default=None, gt=0)
    note: str = ""

    @model_validator(mode="after")
    def _check(self) -> ManualInvestigation:
        if self.start and self.lookback_minutes:
            raise ValueError("give either start or lookback_minutes, not both")
        return self


def _utc(dt: datetime) -> datetime:
    return dt.replace(tzinfo=timezone.utc) if dt.tzinfo is None else dt.astimezone(timezone.utc)


def _parse_time(value: str | None) -> datetime | None:
    if not value or value.startswith("0001-"):  # Alertmanager's zero time
        return None
    try:
        return _utc(datetime.fromisoformat(value.replace("Z", "+00:00")))
    except ValueError:
        return None


def create_app(config: AgentConfig, *, investigate: InvestigateFn | None = None,
               draft_runbook: RunbookFn | None = None) -> FastAPI:
    """Build the app. Tests inject fake investigate/draft_runbook functions."""
    investigate = investigate or investigator.investigate
    draft_runbook = draft_runbook or investigator.draft_runbook
    store = IncidentStore(config.storage.path)
    worker = ThreadPoolExecutor(max_workers=1, thread_name_prefix="investigator")

    # Anything left mid-flight by a previous run will never finish.
    for inc in store.list(limit=1000):
        if inc["status"] in ("queued", "investigating"):
            store.update(inc["id"], status="failed", error="interrupted: the agent restarted")

    def run(incident_id: int) -> None:
        inc = store.get(incident_id)
        if inc is None or not store.transition(incident_id, ("queued",), "investigating"):
            return
        request = InvestigationRequest(
            incident_id=incident_id,
            window_start=datetime.fromisoformat(inc["window_start"]),
            window_end=datetime.fromisoformat(inc["window_end"]),
            source=inc["source"],
            trigger=inc["trigger"],
        )
        try:
            diagnosis = investigate(config, request)
            store.update(incident_id, diagnosis=diagnosis)
            runbook = draft_runbook(config, diagnosis)
            store.update(incident_id, runbook=runbook, status="diagnosed")
            log.info("incident %s diagnosed", incident_id)
        except Exception as e:  # any failure in agent code marks the incident failed, never crashes the server
            log.exception("incident %s failed", incident_id)
            store.update(incident_id, status="failed", error=f"{type(e).__name__}: {e}")

    def enqueue(**kwargs: Any) -> int:
        incident_id = store.create(**kwargs)
        worker.submit(run, incident_id)
        return incident_id

    app = FastAPI(title="sre-agent")
    app.state.store = store
    app.state.worker = worker
    app.add_middleware(CORSMiddleware, allow_origins=config.server.cors_origins,
                       allow_methods=["GET", "POST"], allow_headers=["*"])

    @app.get("/", include_in_schema=False)
    def dashboard() -> FileResponse:
        return FileResponse(DASHBOARD)

    @app.get("/healthz")
    def healthz() -> dict[str, Any]:
        return {"ok": True, "target": config.target.name}

    @app.post("/alerts")
    def alerts(payload: dict[str, Any]) -> dict[str, Any]:
        group_key = payload.get("groupKey") or ""
        if payload.get("status") == "resolved":
            # The alert group cleared; a later firing should start a new incident.
            store.mark_resolved(group_key)
            return {"action": "resolved"}

        firing = [a for a in payload.get("alerts", []) if a.get("status") == "firing"]
        if not firing:
            return {"action": "ignored", "reason": "no firing alerts"}

        # Alertmanager re-sends a group when new alerts join it and on repeat_interval.
        # One incident per group until it resolves; the extra notifications are dropped.
        existing = store.find_unresolved(group_key) if group_key else None
        if existing:
            return {"action": "deduplicated", "incident_id": existing["id"]}

        now = datetime.now(timezone.utc)
        starts = [t for a in firing if (t := _parse_time(a.get("startsAt")))]
        window_start = min(starts, default=now) - timedelta(minutes=config.investigation.pre_alert_minutes)
        trigger = {
            "alerts": [
                {"name": a.get("labels", {}).get("alertname"), "labels": a.get("labels", {}),
                 "annotations": a.get("annotations", {}), "starts_at": a.get("startsAt")}
                for a in firing
            ],
            "common_labels": payload.get("commonLabels", {}),
        }
        incident_id = enqueue(source="alertmanager", window_start=window_start, window_end=now,
                              trigger=trigger, dedup_key=group_key or None)
        return {"action": "created", "incident_id": incident_id}

    @app.post("/investigate", status_code=202)
    def manual(body: ManualInvestigation) -> dict[str, Any]:
        end = _utc(body.end) if body.end else datetime.now(timezone.utc)
        if body.start:
            start = _utc(body.start)
        else:
            start = end - timedelta(minutes=body.lookback_minutes or config.investigation.lookback_minutes)
        if start >= end:
            raise HTTPException(422, "start must be before end")
        incident_id = enqueue(source="manual", window_start=start, window_end=end, trigger={"note": body.note})
        return {"incident_id": incident_id}

    @app.get("/incidents")
    def list_incidents(limit: int = 50) -> list[dict[str, Any]]:
        return store.list(limit=min(max(limit, 1), 500))

    @app.get("/incidents/{incident_id}")
    def get_incident(incident_id: int) -> dict[str, Any]:
        inc = store.get(incident_id)
        if inc is None:
            raise HTTPException(404, "incident not found")
        return inc

    def _decide(incident_id: int, allowed_from: tuple[str, ...], to: str) -> dict[str, Any]:
        if store.get(incident_id) is None:
            raise HTTPException(404, "incident not found")
        if not store.transition(incident_id, allowed_from, to):
            raise HTTPException(409, f"incident can only be {to} from: {', '.join(allowed_from)}")
        return store.get(incident_id)

    @app.post("/incidents/{incident_id}/approve")
    def approve(incident_id: int) -> dict[str, Any]:
        # Approval is a record of human sign-off only. Executing the runbook is out of scope (v1).
        return _decide(incident_id, ("diagnosed",), "approved")

    @app.post("/incidents/{incident_id}/dismiss")
    def dismiss(incident_id: int) -> dict[str, Any]:
        return _decide(incident_id, ("diagnosed", "failed"), "dismissed")

    return app
