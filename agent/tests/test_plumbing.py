"""Tests for config, storage and triggers. Agent logic is replaced with fakes."""

from pathlib import Path

import pytest
import yaml
from fastapi.testclient import TestClient
from pydantic import ValidationError

from sre_agent.config import AgentConfig, load_config
from sre_agent.server import create_app

REPO = Path(__file__).resolve().parents[2]
EXAMPLE = REPO / "config" / "sim-harness.yaml"


def make_config(tmp_path, **overrides) -> AgentConfig:
    raw = yaml.safe_load(EXAMPLE.read_text())
    raw["storage"] = {"path": str(tmp_path / "incidents.db")}
    raw.update(overrides)
    return AgentConfig.model_validate(raw)


def drain(app) -> None:
    """Wait for queued investigations: the worker is FIFO with one thread."""
    app.state.worker.submit(lambda: None).result(timeout=10)


def alert_payload(status="firing", group="{}:{namespace=\"harness\"}", name="HighLatency"):
    return {
        "status": status, "groupKey": group, "commonLabels": {"namespace": "harness"},
        "alerts": [{"status": status, "labels": {"alertname": name, "namespace": "harness"},
                    "annotations": {"summary": "p99 high"}, "startsAt": "2026-12-05T10:00:00Z"}],
    }


def fake_investigate(config, request):
    return {"summary": "s", "root_cause": {"category": "cpu_saturation"}, "confidence": 0.9,
            "evidence": [], "affected_resources": [], "seen_window": [request.window_start.isoformat()]}


def fake_runbook(config, diagnosis):
    return "# Runbook\n1. Do the thing"


# ---------- config ----------

def test_example_config_loads():
    cfg = load_config(EXAMPLE)
    assert cfg.target.namespace == "harness"
    assert [w.name for w in cfg.workloads_by_role("dependency")] == ["downstream"]


def test_config_rejects_typos(tmp_path):
    raw = yaml.safe_load(EXAMPLE.read_text())
    raw["target"]["namespce"] = "oops"
    with pytest.raises(ValidationError, match="namespce"):
        AgentConfig.model_validate(raw)


def test_config_requires_a_service_workload():
    raw = yaml.safe_load(EXAMPLE.read_text())
    for w in raw["target"]["workloads"]:
        w["role"] = "dependency"
    with pytest.raises(ValidationError, match="role 'service'"):
        AgentConfig.model_validate(raw)


# ---------- triggers + storage ----------

def test_alert_creates_incident_and_diagnoses(tmp_path):
    app = create_app(make_config(tmp_path), investigate=fake_investigate, draft_runbook=fake_runbook)
    client = TestClient(app)
    r = client.post("/alerts", json=alert_payload()).json()
    assert r["action"] == "created"
    drain(app)
    inc = client.get(f"/incidents/{r['incident_id']}").json()
    assert inc["status"] == "diagnosed"
    assert inc["runbook"].startswith("# Runbook")
    assert inc["trigger"]["alerts"][0]["name"] == "HighLatency"
    # window starts pre_alert_minutes (10) before the alert's startsAt
    assert inc["window_start"] == "2026-12-05T09:50:00+00:00"


def test_alert_group_deduplicates_until_resolved(tmp_path):
    app = create_app(make_config(tmp_path), investigate=fake_investigate, draft_runbook=fake_runbook)
    client = TestClient(app)
    first = client.post("/alerts", json=alert_payload()).json()
    again = client.post("/alerts", json=alert_payload(name="HighErrorRate")).json()
    assert again == {"action": "deduplicated", "incident_id": first["incident_id"]}
    assert client.post("/alerts", json=alert_payload(status="resolved")).json()["action"] == "resolved"
    after = client.post("/alerts", json=alert_payload()).json()
    assert after["action"] == "created" and after["incident_id"] != first["incident_id"]


def test_manual_investigation_window(tmp_path):
    app = create_app(make_config(tmp_path), investigate=fake_investigate, draft_runbook=fake_runbook)
    client = TestClient(app)
    r = client.post("/investigate", json={"start": "2026-12-05T10:00:00Z", "end": "2026-12-05T10:20:00Z", "note": "test"})
    assert r.status_code == 202
    drain(app)
    inc = client.get(f"/incidents/{r.json()['incident_id']}").json()
    assert (inc["window_start"], inc["window_end"]) == ("2026-12-05T10:00:00+00:00", "2026-12-05T10:20:00+00:00")
    assert client.post("/investigate", json={"start": "2026-12-05T10:20:00Z", "end": "2026-12-05T10:00:00Z"}).status_code == 422


def test_unimplemented_agent_marks_incident_failed(tmp_path):
    app = create_app(make_config(tmp_path))  # real investigator.py stubs
    client = TestClient(app)
    incident_id = client.post("/investigate", json={}).json()["incident_id"]
    drain(app)
    inc = client.get(f"/incidents/{incident_id}").json()
    assert inc["status"] == "failed"
    assert "NotImplementedError" in inc["error"]


def test_approve_and_dismiss_rules(tmp_path):
    app = create_app(make_config(tmp_path), investigate=fake_investigate, draft_runbook=fake_runbook)
    client = TestClient(app)
    incident_id = client.post("/investigate", json={}).json()["incident_id"]
    drain(app)
    assert client.post(f"/incidents/{incident_id}/approve").json()["status"] == "approved"
    assert client.post(f"/incidents/{incident_id}/dismiss").status_code == 409  # already decided
    assert client.post("/incidents/999/approve").status_code == 404


def test_restart_fails_interrupted_incidents(tmp_path):
    cfg = make_config(tmp_path)
    from sre_agent.store import IncidentStore
    from datetime import datetime, timezone
    store = IncidentStore(cfg.storage.path)
    now = datetime.now(timezone.utc)
    stuck = store.create(source="manual", window_start=now, window_end=now, trigger={})
    store.update(stuck, status="investigating")
    app = create_app(cfg, investigate=fake_investigate, draft_runbook=fake_runbook)
    assert app.state.store.get(stuck)["status"] == "failed"


# ---------- dashboard ----------

def test_dashboard_is_served(tmp_path):
    client = TestClient(create_app(make_config(tmp_path), investigate=fake_investigate, draft_runbook=fake_runbook))
    r = client.get("/")
    assert r.status_code == 200 and "text/html" in r.headers["content-type"]
    assert "/incidents" in r.text


def test_dashboard_never_uses_innerhtml():
    # Diagnoses are LLM output; the page must write them as text, never as markup.
    page = (REPO / "agent" / "sre_agent" / "static" / "index.html").read_text()
    assert "innerHTML" not in page.replace("never innerHTML", "")
