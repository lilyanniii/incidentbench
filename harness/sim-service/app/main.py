"""Simulated inference service.

Request path:  POST /predict -> bounded queue -> one of N workers
                 worker: fetch features from downstream, then "run the model"

The workers stand in for a fixed number of model slots (like GPU batch slots).
If requests arrive faster than the workers finish them, the queue grows, and when
it is full new requests are rejected with 503 (load shedding) instead of piling up.

"Model time" is part real CPU work and part sleep. The CPU part is what makes the
cpu-stress chaos experiment show up in latency: under CPU throttling the same
amount of work takes longer in wall-clock time.
"""

import asyncio
import hashlib
import os
import random
import time
from contextlib import asynccontextmanager

import httpx
from fastapi import FastAPI, Response
from fastapi.responses import JSONResponse
from prometheus_client import CONTENT_TYPE_LATEST, Counter, Gauge, Histogram, generate_latest

DOWNSTREAM_URL = os.getenv("DOWNSTREAM_URL", "http://localhost:8001/work")
DOWNSTREAM_TIMEOUT_S = float(os.getenv("DOWNSTREAM_TIMEOUT_S", "1.0"))
WORKERS = int(os.getenv("WORKERS", "4"))
QUEUE_MAX = int(os.getenv("QUEUE_MAX", "50"))
REQUEST_TIMEOUT_S = float(os.getenv("REQUEST_TIMEOUT_S", "4.0"))
MODEL_MEDIAN_MS = float(os.getenv("MODEL_MEDIAN_MS", "40"))
MODEL_SIGMA = float(os.getenv("MODEL_SIGMA", "0.4"))
MODEL_CPU_FRACTION = float(os.getenv("MODEL_CPU_FRACTION", "0.3"))

LATENCY_BUCKETS = (0.01, 0.025, 0.05, 0.075, 0.1, 0.15, 0.25, 0.5, 1, 2, 4, 8)

REQUESTS = Counter("sim_requests_total", "Predict requests", ["status"])
LATENCY = Histogram(
    "sim_request_latency_seconds",
    "End-to-end /predict latency, including time waiting in the queue",
    buckets=LATENCY_BUCKETS,
)
QUEUE_DEPTH = Gauge("sim_queue_depth", "Requests waiting for a worker")
DOWNSTREAM_LATENCY = Histogram(
    "sim_downstream_latency_seconds",
    "Latency of calls to the downstream service, as seen by the sim service",
    buckets=LATENCY_BUCKETS,
)

queue: asyncio.Queue
client: httpx.AsyncClient
HASHES_PER_MS = 1.0  # set by calibrate() at startup
_BLOCK = os.urandom(4096)


def calibrate() -> float:
    """Count how many hashes take 1 ms on this machine with no contention.

    The CPU work is then a fixed number of hashes, not a fixed duration, so it
    really does take longer when the container is throttled.
    """
    n, start = 0, time.perf_counter()
    while time.perf_counter() - start < 0.2:
        hashlib.sha256(_BLOCK).digest()
        n += 1
    return n / 200


def burn_cpu(ms: float) -> None:
    for _ in range(int(ms * HASHES_PER_MS)):
        hashlib.sha256(_BLOCK).digest()


async def handle(prompt: str) -> dict:
    # 1. Feature lookup on the downstream dependency.
    start = time.perf_counter()
    try:
        r = await client.get(DOWNSTREAM_URL)
        r.raise_for_status()
        features = r.json()["features"]
    finally:
        DOWNSTREAM_LATENCY.observe(time.perf_counter() - start)

    # 2. "Inference": lognormal duration, split into CPU work and waiting.
    model_ms = random.lognormvariate(0, MODEL_SIGMA) * MODEL_MEDIAN_MS
    await asyncio.to_thread(burn_cpu, model_ms * MODEL_CPU_FRACTION)
    await asyncio.sleep(model_ms * (1 - MODEL_CPU_FRACTION) / 1000)
    return {"label": random.choice(["positive", "negative"]), "score": sum(features) / len(features)}


async def worker() -> None:
    while True:
        prompt, fut = await queue.get()
        QUEUE_DEPTH.set(queue.qsize())
        if fut.cancelled():  # the caller already gave up; don't waste a slot
            continue
        try:
            fut.set_result(await handle(prompt))
        except Exception as e:
            if not fut.done():
                fut.set_exception(e)


@asynccontextmanager
async def lifespan(_: FastAPI):
    global queue, client, HASHES_PER_MS
    HASHES_PER_MS = calibrate()
    queue = asyncio.Queue(maxsize=QUEUE_MAX)
    client = httpx.AsyncClient(timeout=DOWNSTREAM_TIMEOUT_S)
    tasks = [asyncio.create_task(worker()) for _ in range(WORKERS)]
    yield
    for t in tasks:
        t.cancel()
    await client.aclose()


app = FastAPI(title="sim-service", lifespan=lifespan)


@app.get("/metrics")
def metrics():
    return Response(generate_latest(), media_type=CONTENT_TYPE_LATEST)


@app.get("/healthz")
async def healthz():
    return {"ok": True}


@app.post("/predict")
async def predict(body: dict):
    start = time.perf_counter()
    fut = asyncio.get_running_loop().create_future()
    try:
        queue.put_nowait((body.get("prompt", ""), fut))
        QUEUE_DEPTH.set(queue.qsize())
        result = await asyncio.wait_for(fut, REQUEST_TIMEOUT_S)
        REQUESTS.labels(status="ok").inc()
        return result
    except asyncio.QueueFull:
        REQUESTS.labels(status="error").inc()
        return JSONResponse({"error": "queue full"}, status_code=503)
    except asyncio.TimeoutError:
        REQUESTS.labels(status="error").inc()
        return JSONResponse({"error": "timed out"}, status_code=504)
    except httpx.HTTPError as e:
        REQUESTS.labels(status="error").inc()
        return JSONResponse({"error": f"downstream: {type(e).__name__}"}, status_code=502)
    finally:
        LATENCY.observe(time.perf_counter() - start)
