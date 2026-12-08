"""inference-api: the service under test in the reference target.

Request path:  POST /predict -> bounded queue -> one of N workers
  worker: 1. run the request filter rules over the prompt   (rules.json)
          2. fetch features from feature-store over HTTPS
          3. "run the model" (part CPU work, part waiting)
          4. score with the feature weights                 (features.json)

Runtime config lives in a mounted ConfigMap and is hot-reloaded, the way many
production services pick up rules, feature lists and policies without a
deploy. Several benchmark scenarios work by pushing a bad version of one of
these files, because that is how a large share of real outages start.

Nothing in here knows about the benchmark. It is a plausible small service with
plausible failure behaviour, and it logs and exports metrics the way a
reasonable team would.
"""

import asyncio
import hashlib
import json
import logging
import os
import random
import re
import ssl
import sys
import threading
import time
import traceback
from contextlib import asynccontextmanager

import httpx
from fastapi import FastAPI, Response
from fastapi.responses import JSONResponse
from prometheus_client import CONTENT_TYPE_LATEST, Counter, Gauge, Histogram, generate_latest

DEPENDENCY_URL = os.getenv("DEPENDENCY_URL", "https://localhost:8443/features")
DEPENDENCY_CA_FILE = os.getenv("DEPENDENCY_CA_FILE", "/etc/dependency-ca/ca.crt")
DEPENDENCY_TIMEOUT_S = float(os.getenv("DEPENDENCY_TIMEOUT_S", "1.0"))
CONFIG_DIR = os.getenv("CONFIG_DIR", "/etc/inference-api")
CONFIG_POLL_S = float(os.getenv("CONFIG_POLL_S", "2"))
WORKERS = int(os.getenv("WORKERS", "4"))
QUEUE_MAX = int(os.getenv("QUEUE_MAX", "50"))
REQUEST_TIMEOUT_S = float(os.getenv("REQUEST_TIMEOUT_S", "4.0"))
MODEL_MEDIAN_MS = float(os.getenv("MODEL_MEDIAN_MS", "40"))
MODEL_SIGMA = float(os.getenv("MODEL_SIGMA", "0.4"))
MODEL_CPU_FRACTION = float(os.getenv("MODEL_CPU_FRACTION", "0.3"))
# The scoring module preallocates room for this many features.
MAX_FEATURES = int(os.getenv("MAX_FEATURES", "200"))

# ---------- logging ----------


class _Fmt(logging.Formatter):
    def format(self, record):
        ts = time.strftime("%Y-%m-%dT%H:%M:%S", time.gmtime(record.created)) + f".{int(record.msecs):03d}Z"
        return f"{ts} level={record.levelname} logger={record.name} msg={json.dumps(record.getMessage())}"


_h = logging.StreamHandler(sys.stdout)
_h.setFormatter(_Fmt())
logging.basicConfig(level=logging.INFO, handlers=[_h])
log = logging.getLogger("inference-api")
logging.getLogger("uvicorn.access").disabled = True  # 20 lines/s of 200s helps nobody
logging.getLogger("httpx").setLevel(logging.WARNING)


class ErrorLog:
    """Logs the first occurrence of each error kind, then a count every 10 s.

    At 20 req/s, logging every failure would be thousands of identical lines.
    This keeps the first message verbatim, which is the one an engineer needs.
    """

    def __init__(self, window_s: float = 10.0):
        self.window_s = window_s
        self.lock = threading.Lock()
        self.counts: dict[str, int] = {}
        self.first_seen: dict[str, float] = {}

        self.last_msg: dict[str, str] = {}

    def error(self, kind: str, msg: str) -> None:
        now = time.monotonic()
        with self.lock:
            self._roll(kind, now)
            if kind not in self.first_seen:
                self.first_seen[kind] = now
                self.counts[kind] = 0
                log.error(msg)
            else:
                self.counts[kind] += 1
                self.last_msg[kind] = msg

    def _roll(self, kind: str, now: float) -> None:
        if kind in self.first_seen and now - self.first_seen[kind] >= self.window_s:
            n = self.counts.pop(kind, 0)
            del self.first_seen[kind]
            if n:
                log.error(f"previous error repeated {n} times in {self.window_s:.0f}s: {self.last_msg[kind]}")

    def flush(self) -> None:
        now = time.monotonic()
        with self.lock:
            for kind in list(self.first_seen):
                self._roll(kind, now)


errors = ErrorLog()

# ---------- metrics ----------

BUCKETS = (0.01, 0.025, 0.05, 0.075, 0.1, 0.15, 0.25, 0.5, 1, 2, 4, 8)
REQUESTS = Counter("inference_requests_total", "Predict requests", ["status"])
ERRORS = Counter("inference_errors_total", "Failed predict requests by reason", ["reason"])
LATENCY = Histogram("inference_request_latency_seconds", "End-to-end /predict latency incl. queueing", buckets=BUCKETS)
QUEUE_DEPTH = Gauge("inference_queue_depth", "Requests waiting for a worker")
DEP_LATENCY = Histogram(
    "inference_dependency_latency_seconds", "Feature-store call latency as seen by this service", buckets=BUCKETS
)
DEP_REQUESTS = Counter("inference_dependency_requests_total", "Feature-store calls", ["outcome"])
RELOADS = Counter("inference_config_reloads_total", "Config file reloads", ["file", "result"])
LAST_RELOAD = Gauge("inference_config_last_reload_timestamp_seconds", "Last successful reload time", ["file"])
FEATURES_LOADED = Gauge("inference_features_loaded", "Features in the active feature file")

# ---------- runtime config ----------


class FeatureModuleError(Exception):
    pass


class State:
    rules: list[tuple[str, re.Pattern]] = []
    weights: list[float] = []
    feature_error: str | None = None
    quota_limit: int = 0
    hashes: dict[str, str] = {}


state = State()


def _apply_rules(doc) -> None:
    compiled = [(r["name"], re.compile(r["pattern"])) for r in doc["rules"]]
    state.rules = compiled
    log.info(f"rules.json applied: {len(compiled)} rules [{', '.join(n for n, _ in compiled)}]")


def _apply_features(doc) -> None:
    feats = doc["features"]
    version = doc.get("version", "?")
    if len(feats) > MAX_FEATURES:
        # Like a fixed-size buffer: the module refuses to run rather than
        # silently truncating. Every scoring call fails until this is fixed.
        state.feature_error = (
            f"feature file version {version} has {len(feats)} features, more than the preallocated limit of {MAX_FEATURES}"
        )
        FEATURES_LOADED.set(len(feats))
        log.error(f"features.json applied with errors: {state.feature_error}")
        return
    state.weights = [float(f["weight"]) for f in feats]
    state.feature_error = None
    FEATURES_LOADED.set(len(feats))
    log.info(f"features.json applied: version {version}, {len(feats)} features")


def _apply_policy(doc) -> None:
    # The quota code assumes every field is present. A policy row with a blank
    # field takes the whole process down, the way a nil dereference would.
    quota = doc["quota"]
    state.quota_limit = int(quota["default_limit"]) * int(quota.get("burst_multiplier", 1))
    log.info(f"policy.json applied: quota limit {state.quota_limit} req/min per client")


APPLIERS = {"rules.json": _apply_rules, "features.json": _apply_features, "policy.json": _apply_policy}


def load_config(initial: bool) -> None:
    for name, apply in APPLIERS.items():
        path = os.path.join(CONFIG_DIR, name)
        try:
            with open(path, "rb") as f:
                raw = f.read()
        except FileNotFoundError:
            continue
        digest = hashlib.sha256(raw).hexdigest()[:12]
        if state.hashes.get(name) == digest:
            continue
        if not initial:
            log.info(f"config change detected: {name} {state.hashes.get(name, 'none')} -> {digest}")
        try:
            doc = json.loads(raw)
        except json.JSONDecodeError as e:
            RELOADS.labels(name, "failure").inc()
            log.error(f"{name}: invalid JSON, keeping previous version: {e}")
            state.hashes[name] = digest
            continue
        try:
            apply(doc)
        except Exception:
            if name == "policy.json":
                log.critical(f"unhandled error applying {name}; exiting\n{traceback.format_exc()}")
                logging.shutdown()
                os._exit(70)
            RELOADS.labels(name, "failure").inc()
            log.error(f"{name}: could not apply, keeping previous version\n{traceback.format_exc()}")
            state.hashes[name] = digest
            continue
        state.hashes[name] = digest
        RELOADS.labels(name, "success").inc()
        LAST_RELOAD.labels(name).set(time.time())


def config_watcher() -> None:
    while True:
        time.sleep(CONFIG_POLL_S)
        try:
            load_config(initial=False)
        except Exception:
            log.exception("config watcher failed")
        errors.flush()


# ---------- request handling ----------

queue: asyncio.Queue
client: httpx.AsyncClient
HASHES_PER_MS = 1.0
_BLOCK = os.urandom(4096)


def calibrate() -> float:
    """Hashes per ms with no contention, so CPU work is a fixed amount of work."""
    n, start = 0, time.perf_counter()
    while time.perf_counter() - start < 0.2:
        hashlib.sha256(_BLOCK).digest()
        n += 1
    return n / 200


def filter_and_compute(prompt: str, model_cpu_ms: float) -> str | None:
    """CPU part of a request: request filter rules, then model compute."""
    for name, pattern in state.rules:
        if pattern.search(prompt):
            return name
    for _ in range(int(model_cpu_ms * HASHES_PER_MS)):
        hashlib.sha256(_BLOCK).digest()
    return None


async def handle(prompt: str) -> dict:
    model_ms = random.lognormvariate(0, MODEL_SIGMA) * MODEL_MEDIAN_MS
    blocked = await asyncio.to_thread(filter_and_compute, prompt, model_ms * MODEL_CPU_FRACTION)
    if blocked:
        return {"blocked_by": blocked}

    start = time.perf_counter()
    try:
        r = await client.get(DEPENDENCY_URL)
        r.raise_for_status()
        features = r.json()["features"]
        DEP_REQUESTS.labels("ok").inc()
    except Exception:
        DEP_REQUESTS.labels("error").inc()
        raise
    finally:
        DEP_LATENCY.observe(time.perf_counter() - start)

    await asyncio.sleep(model_ms * (1 - MODEL_CPU_FRACTION) / 1000)
    if state.feature_error:
        raise FeatureModuleError(state.feature_error)
    w = state.weights or [1.0]
    score = sum(f * w[i % len(w)] for i, f in enumerate(features)) / len(features)
    return {"label": "positive" if score > 0.5 else "negative", "score": round(score, 4)}


async def worker() -> None:
    while True:
        prompt, fut = await queue.get()
        QUEUE_DEPTH.set(queue.qsize())
        if fut.cancelled():
            continue
        try:
            fut.set_result(await handle(prompt))
        except Exception as e:
            if not fut.done():
                fut.set_exception(e)


@asynccontextmanager
async def lifespan(_: FastAPI):
    global queue, client, HASHES_PER_MS
    load_config(initial=True)
    threading.Thread(target=config_watcher, daemon=True, name="config-watcher").start()
    HASHES_PER_MS = calibrate()
    queue = asyncio.Queue(maxsize=QUEUE_MAX)
    verify: ssl.SSLContext | bool = True
    if os.path.exists(DEPENDENCY_CA_FILE):
        verify = ssl.create_default_context(cafile=DEPENDENCY_CA_FILE)
    # A new connection per call (no keep-alive pool). Simple and predictable;
    # it also means DNS and TLS are exercised on every request.
    client = httpx.AsyncClient(
        timeout=DEPENDENCY_TIMEOUT_S, verify=verify, limits=httpx.Limits(max_keepalive_connections=0)
    )
    tasks = [asyncio.create_task(worker()) for _ in range(WORKERS)]
    log.info(f"started: {WORKERS} workers, dependency {DEPENDENCY_URL}")
    yield
    for t in tasks:
        t.cancel()
    await client.aclose()


app = FastAPI(title="inference-api", lifespan=lifespan)


@app.get("/metrics")
def metrics():
    return Response(generate_latest(), media_type=CONTENT_TYPE_LATEST)


@app.get("/healthz")
async def healthz():
    return {"ok": True}


def _fail(reason: str, status: int, kind: str, msg: str) -> JSONResponse:
    REQUESTS.labels("error").inc()
    ERRORS.labels(reason).inc()
    errors.error(kind, msg)
    return JSONResponse({"error": reason}, status_code=status)


@app.post("/predict")
async def predict(body: dict):
    start = time.perf_counter()
    fut = asyncio.get_running_loop().create_future()
    try:
        queue.put_nowait((body.get("prompt", ""), fut))
        QUEUE_DEPTH.set(queue.qsize())
        result = await asyncio.wait_for(fut, REQUEST_TIMEOUT_S)
        REQUESTS.labels("ok").inc()
        return result
    except asyncio.QueueFull:
        return _fail("queue_full", 503, "queue_full", f"request rejected: queue full ({QUEUE_MAX} waiting)")
    except asyncio.TimeoutError:
        return _fail("timeout", 504, "timeout", f"request timed out after {REQUEST_TIMEOUT_S}s")
    except httpx.HTTPStatusError as e:
        return _fail(
            "dependency_http_error", 502, "dep_status",
            f"feature-store call failed: HTTP {e.response.status_code} from {DEPENDENCY_URL}",
        )
    except httpx.HTTPError as e:
        name = type(e).__name__
        return _fail(
            "dependency_" + re.sub(r"(?<!^)(?=[A-Z])", "_", name).lower(), 502, "dep_" + name,
            f"feature-store call failed: {name}: {e} (url={DEPENDENCY_URL})",
        )
    except FeatureModuleError as e:
        return _fail("feature_module", 500, "feature_module", f"scoring failed: feature module error: {e}")
    finally:
        LATENCY.observe(time.perf_counter() - start)
