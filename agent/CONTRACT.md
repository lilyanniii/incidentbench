# Agent contract (tasks 3.2–3.6 are yours)

The server, storage and dashboard (Claude Code's tasks) call two functions in
[sre_agent/investigator.py](sre_agent/investigator.py). Everything else about the
agent's design is up to you: tool code, prompts, the loop, and the grounding check.

## What you receive

```python
investigate(config: AgentConfig, request: InvestigationRequest) -> dict
draft_runbook(config: AgentConfig, diagnosis: dict) -> str   # Markdown
```

- `config` is the validated YAML file ([sre_agent/config.py](sre_agent/config.py)).
  It's the **only** place your code learns names: the namespace, workload selectors,
  Prometheus URL, model and budgets. Hardcoding `sim-service`, `harness` or any metric
  name breaks the Milestone 4 generality test.
- `request` has `window_start` / `window_end` (UTC), `source` (`alertmanager` or
  `manual`) and `trigger`: the firing alerts' labels and annotations, or a manual note.
  Alerts describe **symptoms** ("p99 latency above 1s"), never causes.

Both functions run on a worker thread, one investigation at a time, so blocking calls
are fine. Raising any exception marks the incident `failed`, and the message is shown
on the dashboard.

## What `investigate()` must return

A JSON-serialisable dict. The dashboard renders these fields (from the spec, task 3.4):

| Field | Type | Dashboard shows it as |
|---|---|---|
| `summary` | string | Headline of the incident |
| `root_cause` | string **or** object | The conclusion. If an object, include a human-readable `description`. |
| `confidence` | number 0–1 **or** string | Badge |
| `evidence` | list of objects | The evidence trail, in order |
| `affected_resources` | list of strings | Chips (pods, deployments, ...) |

Each `evidence` item should have at least:

| Field | Meaning |
|---|---|
| `source` | Where it came from, e.g. `"metric"`, `"log"`, `"event"` |
| `observation` | What changed, e.g. "p99 latency rose from 0.14 s to 3.5 s" |
| `timestamp` | ISO 8601, when it was observed |

Add any other fields you want (the PromQL query used, a `grounded: true/false` flag
from your grounding check, ...). Storage keeps the whole dict as JSON, and the
dashboard shows extra fields as raw key/value pairs.

## Things to decide (interview material)

- **3.2 tools:** which read-only tools, what each returns, and how you keep big results
  (thousands of series, long logs) from flooding the context window.
- **3.3 discovery:** on a workload it has never seen, how does the agent find the
  metrics that matter? List everything matching `series_selector`, then what?
- **3.4 loop:** stop conditions, what happens when `max_steps` or `max_total_tokens`
  runs out, and how you get a structured result back (structured outputs vs. a final tool call).
- **3.5 grounding:** what counts as "backed by evidence"? Can you check it mechanically,
  for example by re-running the cited queries?
- **3.6 runbook:** what makes a runbook safe for a human to follow? Read-only checks first?
- **Scoring later (4.2):** `eval/ground_truth.yaml` uses three root-cause categories.
  How will you map a free-text root cause onto one of them?
