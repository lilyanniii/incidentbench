"""Agent configuration: everything the agent knows about its target comes from here.

Rule: the agent's code never names a service, namespace, or metric. Those live in a
YAML file (see /config). Pointing the agent at a different workload means writing a
new config file, not changing code. Milestone 4's generality test checks this.

Every model uses extra="forbid", so a typo in the YAML ("namespce:") is an error at
startup instead of a setting that is silently ignored.
"""

from __future__ import annotations

import os
from pathlib import Path
from typing import Literal

import yaml
from pydantic import BaseModel, ConfigDict, Field, model_validator


class _Strict(BaseModel):
    model_config = ConfigDict(extra="forbid", frozen=True)


class Workload(_Strict):
    """One Kubernetes workload the agent should look at."""

    name: str = Field(description="Human-readable name, used in prompts and output")
    selector: str = Field(description="Kubernetes label selector for its pods, e.g. 'app=web'")
    role: Literal["service", "dependency"] = Field(
        default="service",
        description="'service' is what is under investigation; 'dependency' is something it calls",
    )


class TargetConfig(_Strict):
    name: str = Field(description="Name of this target, e.g. the environment or app")
    namespace: str
    workloads: list[Workload] = Field(min_length=1)

    @model_validator(mode="after")
    def _one_service(self) -> TargetConfig:
        if not any(w.role == "service" for w in self.workloads):
            raise ValueError("target.workloads needs at least one workload with role 'service'")
        return self


class PrometheusConfig(_Strict):
    url: str = Field(description="Base URL, e.g. http://localhost:9090")
    timeout_s: float = 10.0
    series_selector: str | None = Field(
        default=None,
        description="Optional PromQL selector that scopes metric discovery, e.g. '{namespace=\"shop\"}'",
    )


class KubernetesConfig(_Strict):
    context: str | None = Field(default=None, description="kubeconfig context; None = current context")


class LogsConfig(_Strict):
    source: Literal["kubernetes"] = "kubernetes"  # pod logs via the Kubernetes API
    max_lines: int = Field(default=200, gt=0, description="Cap per fetch, to protect the context window")


class ModelConfig(_Strict):
    name: str = "claude-opus-5-5"
    effort: Literal["low", "medium", "high", "xhigh", "max"] = "high"
    max_tokens: int = Field(default=16000, gt=0, description="Per-response output cap")
    max_steps: int = Field(default=20, gt=0, description="Max tool-use round trips per investigation")
    max_total_tokens: int = Field(default=300_000, gt=0, description="Budget across the whole investigation")


class InvestigationConfig(_Strict):
    lookback_minutes: int = Field(default=15, gt=0, description="Window for a manual investigation with no times given")
    pre_alert_minutes: int = Field(default=10, ge=0, description="How far before an alert's start to look")


class StorageConfig(_Strict):
    path: str = "data/incidents.db"


class ServerConfig(_Strict):
    # 0.0.0.0 so Alertmanager inside the kind cluster can reach an agent running on the host.
    host: str = "0.0.0.0"
    port: int = 8080
    # The dashboard is served by the agent itself (same origin), so CORS is off by default.
    # Add origins only if another web app needs to call this API from a browser.
    cors_origins: list[str] = []


class AgentConfig(_Strict):
    target: TargetConfig
    prometheus: PrometheusConfig
    kubernetes: KubernetesConfig = KubernetesConfig()
    logs: LogsConfig = LogsConfig()
    model: ModelConfig = ModelConfig()
    investigation: InvestigationConfig = InvestigationConfig()
    storage: StorageConfig = StorageConfig()
    server: ServerConfig = ServerConfig()

    def workloads_by_role(self, role: str) -> list[Workload]:
        return [w for w in self.target.workloads if w.role == role]


CONFIG_ENV_VAR = "AGENT_CONFIG"


def load_config(path: str | os.PathLike | None = None) -> AgentConfig:
    """Load and validate a config file. Path order: argument, $AGENT_CONFIG.

    The Anthropic API key is deliberately not part of the config: the SDK reads it
    from the environment, so config files can be committed safely.
    """
    path = path or os.environ.get(CONFIG_ENV_VAR)
    if not path:
        raise ValueError(f"no config file given (pass a path or set ${CONFIG_ENV_VAR})")
    with Path(path).open() as f:
        raw = yaml.safe_load(f) or {}
    return AgentConfig.model_validate(raw)
