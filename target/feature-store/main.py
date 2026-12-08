"""feature-store: the dependency in the reference target.

Serves GET /features over HTTPS, with the certificate from a mounted Secret.
The certificate is reloaded when the Secret changes (as with cert-manager), so
a rotation, or a bad rotation, takes effect without a restart. Prometheus
metrics are served on a separate plain-HTTP port, so scraping keeps working
whatever happens to TLS.
"""

import asyncio
import hashlib
import json
import logging
import os
import random
import ssl
import sys
import threading
import time
from datetime import datetime, timezone

import uvicorn
from fastapi import FastAPI, HTTPException
from prometheus_client import Counter, Gauge, Histogram, start_http_server

LATENCY_MEDIAN_MS = float(os.getenv("LATENCY_MEDIAN_MS", "20"))
LATENCY_SIGMA = float(os.getenv("LATENCY_SIGMA", "0.5"))
ERROR_RATE = float(os.getenv("ERROR_RATE", "0.0"))
TLS_CERT = os.getenv("TLS_CERT", "/etc/tls/tls.crt")
TLS_KEY = os.getenv("TLS_KEY", "/etc/tls/tls.key")
PORT = int(os.getenv("PORT", "8443"))
METRICS_PORT = int(os.getenv("METRICS_PORT", "9100"))


class _Fmt(logging.Formatter):
    def format(self, record):
        ts = time.strftime("%Y-%m-%dT%H:%M:%S", time.gmtime(record.created)) + f".{int(record.msecs):03d}Z"
        return f"{ts} level={record.levelname} logger={record.name} msg={json.dumps(record.getMessage())}"


_h = logging.StreamHandler(sys.stdout)
_h.setFormatter(_Fmt())
logging.basicConfig(level=logging.INFO, handlers=[_h])
log = logging.getLogger("feature-store")

REQUESTS = Counter("featurestore_requests_total", "Requests handled", ["status"])
LATENCY = Histogram(
    "featurestore_latency_seconds", "Server-side request latency",
    buckets=(0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5),
)
CERT_EXPIRY = Gauge("featurestore_tls_cert_not_after_timestamp_seconds", "Expiry time of the serving certificate")
CERT_RELOADS = Counter("featurestore_tls_cert_reloads_total", "Serving certificate reloads")

app = FastAPI(title="feature-store")


@app.get("/healthz")
async def healthz():
    return {"ok": True}


@app.get("/features")
async def features():
    start = time.perf_counter()
    try:
        await asyncio.sleep(random.lognormvariate(0, LATENCY_SIGMA) * LATENCY_MEDIAN_MS / 1000)
        if random.random() < ERROR_RATE:
            REQUESTS.labels("error").inc()
            raise HTTPException(status_code=503, detail="injected error")
        REQUESTS.labels("ok").inc()
        return {"features": [random.random() for _ in range(4)]}
    finally:
        LATENCY.observe(time.perf_counter() - start)


def cert_not_after(path: str) -> float:
    info = ssl._ssl._test_decode_cert(path)  # stdlib, no extra dependency
    return datetime.strptime(info["notAfter"], "%b %d %H:%M:%S %Y %Z").replace(tzinfo=timezone.utc).timestamp()


def digest(path: str) -> str:
    with open(path, "rb") as f:
        return hashlib.sha256(f.read()).hexdigest()[:12]


def watch_cert(ctx: ssl.SSLContext) -> None:
    """Reload the certificate into the live SSL context when the Secret changes."""
    current = digest(TLS_CERT)
    while True:
        time.sleep(5)
        try:
            d = digest(TLS_CERT)
            if d == current:
                continue
            ctx.load_cert_chain(TLS_CERT, TLS_KEY)
            current = d
            not_after = cert_not_after(TLS_CERT)
            CERT_EXPIRY.set(not_after)
            CERT_RELOADS.inc()
            log.info(
                f"serving certificate reloaded: sha256 {d}, notAfter "
                f"{datetime.fromtimestamp(not_after, timezone.utc).isoformat()}"
            )
        except Exception as e:  # a half-written Secret: try again next tick
            log.warning(f"certificate reload failed, keeping the previous one: {e}")


def main() -> None:
    start_http_server(METRICS_PORT)
    config = uvicorn.Config(
        app, host="0.0.0.0", port=PORT, ssl_certfile=TLS_CERT, ssl_keyfile=TLS_KEY, access_log=False, log_config=None
    )
    config.load()  # builds config.ssl, the context uvicorn will serve with
    not_after = cert_not_after(TLS_CERT)
    CERT_EXPIRY.set(not_after)
    log.info(
        f"serving https on :{PORT} (cert notAfter {datetime.fromtimestamp(not_after, timezone.utc).isoformat()}), "
        f"metrics on :{METRICS_PORT}"
    )
    threading.Thread(target=watch_cert, args=(config.ssl,), daemon=True, name="cert-watcher").start()
    uvicorn.Server(config).run()


if __name__ == "__main__":
    main()
