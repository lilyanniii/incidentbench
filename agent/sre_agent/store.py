"""Incident storage (task 3.7): one SQLite file, standard library only.

One table: an incident row carries its trigger, the diagnosis and the runbook as
JSON/text columns. The diagnosis schema belongs to your agent code, so storage keeps
it as opaque JSON instead of mirroring its fields in columns.

Lifecycle:  queued -> investigating -> diagnosed -> approved | dismissed
                                   \\-> failed    -> dismissed

A new connection per call keeps this safe to use from the server's worker thread
and request handlers at the same time; WAL mode lets reads proceed during a write.
"""

from __future__ import annotations

import json
import sqlite3
from contextlib import contextmanager
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, Iterator

STATUSES = ("queued", "investigating", "diagnosed", "failed", "approved", "dismissed")
OPEN_STATUSES = ("queued", "investigating", "diagnosed")

SCHEMA = """
CREATE TABLE IF NOT EXISTS incidents (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    created_at     TEXT NOT NULL,
    updated_at     TEXT NOT NULL,
    source         TEXT NOT NULL,              -- alertmanager | manual
    status         TEXT NOT NULL,
    window_start   TEXT NOT NULL,
    window_end     TEXT NOT NULL,
    dedup_key      TEXT,                       -- Alertmanager groupKey
    alert_resolved INTEGER NOT NULL DEFAULT 0, -- 1 once Alertmanager reports the group resolved
    trigger        TEXT NOT NULL DEFAULT '{}', -- JSON
    diagnosis      TEXT,                       -- JSON, from your investigate()
    runbook        TEXT,                       -- Markdown, from your draft_runbook()
    error          TEXT
);
CREATE INDEX IF NOT EXISTS idx_incidents_dedup ON incidents (dedup_key, alert_resolved);
"""


def _now() -> str:
    return datetime.now(timezone.utc).isoformat(timespec="seconds")


def _iso(dt: datetime) -> str:
    return dt.astimezone(timezone.utc).isoformat(timespec="seconds")


class IncidentStore:
    def __init__(self, path: str | Path):
        self.path = Path(path)
        self.path.parent.mkdir(parents=True, exist_ok=True)
        with self._conn() as c:
            c.execute("PRAGMA journal_mode=WAL")
            c.executescript(SCHEMA)

    @contextmanager
    def _conn(self) -> Iterator[sqlite3.Connection]:
        conn = sqlite3.connect(self.path, timeout=10)
        conn.row_factory = sqlite3.Row
        try:
            with conn:  # commits on success, rolls back on exception
                yield conn
        finally:
            conn.close()

    @staticmethod
    def _row(row: sqlite3.Row | None) -> dict[str, Any] | None:
        if row is None:
            return None
        d = dict(row)
        d["trigger"] = json.loads(d["trigger"])
        d["diagnosis"] = json.loads(d["diagnosis"]) if d["diagnosis"] else None
        d["alert_resolved"] = bool(d["alert_resolved"])
        return d

    def create(self, *, source: str, window_start: datetime, window_end: datetime,
               trigger: dict[str, Any], dedup_key: str | None = None) -> int:
        now = _now()
        with self._conn() as c:
            cur = c.execute(
                "INSERT INTO incidents (created_at, updated_at, source, status, window_start, window_end, dedup_key, trigger)"
                " VALUES (?, ?, ?, 'queued', ?, ?, ?, ?)",
                (now, now, source, _iso(window_start), _iso(window_end), dedup_key, json.dumps(trigger)),
            )
            return int(cur.lastrowid)

    def get(self, incident_id: int) -> dict[str, Any] | None:
        with self._conn() as c:
            return self._row(c.execute("SELECT * FROM incidents WHERE id = ?", (incident_id,)).fetchone())

    def list(self, limit: int = 50) -> list[dict[str, Any]]:
        with self._conn() as c:
            rows = c.execute("SELECT * FROM incidents ORDER BY id DESC LIMIT ?", (limit,)).fetchall()
        return [self._row(r) for r in rows]

    def find_unresolved(self, dedup_key: str) -> dict[str, Any] | None:
        """The open incident for an alert group that Alertmanager hasn't reported resolved."""
        placeholders = ",".join("?" * len(OPEN_STATUSES))
        with self._conn() as c:
            row = c.execute(
                f"SELECT * FROM incidents WHERE dedup_key = ? AND alert_resolved = 0"
                f" AND status IN ({placeholders}) ORDER BY id DESC LIMIT 1",
                (dedup_key, *OPEN_STATUSES),
            ).fetchone()
        return self._row(row)

    def mark_resolved(self, dedup_key: str) -> None:
        with self._conn() as c:
            c.execute("UPDATE incidents SET alert_resolved = 1, updated_at = ? WHERE dedup_key = ?", (_now(), dedup_key))

    def update(self, incident_id: int, *, status: str | None = None, diagnosis: dict[str, Any] | None = None,
               runbook: str | None = None, error: str | None = None) -> None:
        sets, args = ["updated_at = ?"], [_now()]
        if status is not None:
            if status not in STATUSES:
                raise ValueError(f"unknown status {status!r}")
            sets.append("status = ?"); args.append(status)
        if diagnosis is not None:
            sets.append("diagnosis = ?"); args.append(json.dumps(diagnosis, default=str))
        if runbook is not None:
            sets.append("runbook = ?"); args.append(runbook)
        if error is not None:
            sets.append("error = ?"); args.append(error)
        with self._conn() as c:
            c.execute(f"UPDATE incidents SET {', '.join(sets)} WHERE id = ?", (*args, incident_id))

    def transition(self, incident_id: int, allowed_from: tuple[str, ...], to: str) -> bool:
        """Atomically move to `to` only if the current status is in `allowed_from`."""
        placeholders = ",".join("?" * len(allowed_from))
        with self._conn() as c:
            cur = c.execute(
                f"UPDATE incidents SET status = ?, updated_at = ? WHERE id = ? AND status IN ({placeholders})",
                (to, _now(), incident_id, *allowed_from),
            )
            return cur.rowcount == 1
