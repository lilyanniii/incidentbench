"""Downstream mock: a stand-in for a dependency the sim service calls (think feature store).

It only has to be a believable dependency with its own metrics. Latency and error
rate are set through env vars, so the baseline can be tuned without rebuilding.
Chaos Mesh injects the real failures at the network layer in Milestone 2.
"""

import asyncio
import os
import random
import time

from fastapi import FastAPI, HTTPException, Response
from prometheus_client import CONTENT_TYPE_LATEST, Counter, Histogram, generate_latest

# Median latency in ms. Lognormal sigma controls how heavy the tail is.
LATENCY_MEDIAN_MS = float(os.getenv("LATENCY_MEDIAN_MS", "20"))
LATENCY_SIGMA = float(os.getenv("LATENCY_SIGMA", "0.5"))
ERROR_RATE = float(os.getenv("ERROR_RATE", "0.0"))

REQUESTS = Counter(
    "downstream_requests_total",
    "Requests handled by the downstream service",
    ["status"],
)
LATENCY = Histogram(
    "downstream_latency_seconds",
    "Server-side latency of downstream requests",
    buckets=(0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5),
)

app = FastAPI(title="downstream")


# A plain route rather than app.mount(): a mounted app answers /metrics with a
# 307 redirect to /metrics/.
@app.get("/metrics")
def metrics():
    return Response(generate_latest(), media_type=CONTENT_TYPE_LATEST)


@app.get("/healthz")
async def healthz():
    return {"ok": True}


@app.get("/work")
async def work():
    start = time.perf_counter()
    try:
        # lognormvariate(mu, sigma) has median e^mu, so mu = ln(median).
        delay_ms = random.lognormvariate(0, LATENCY_SIGMA) * LATENCY_MEDIAN_MS
        await asyncio.sleep(delay_ms / 1000)
        if random.random() < ERROR_RATE:
            REQUESTS.labels(status="error").inc()
            raise HTTPException(status_code=503, detail="injected error")
        REQUESTS.labels(status="ok").inc()
        return {"features": [random.random() for _ in range(4)]}
    finally:
        LATENCY.observe(time.perf_counter() - start)
