"""Open-loop load generator for the sim service.

Modes:
  steady  constant --rps for --duration seconds
  burst   --rps baseline, rising to --burst-rps for --burst-seconds every --period seconds

Open loop means requests fire on a fixed schedule whether or not earlier ones have
returned. A closed-loop client (send, wait, send) slows down when the service slows
down, which hides the slowdown (the "coordinated omission" problem). --max-inflight
caps concurrent requests so a dead service can't make this process use unbounded memory.
Requests over the cap are counted as "dropped".
"""

import argparse
import asyncio
import random
import time
from collections import Counter

import httpx

PROMPTS = ["classify this ticket", "summarize the doc", "translate hello", "rank these items"]


def current_rps(args, elapsed: float) -> float:
    if args.mode == "burst" and (elapsed % args.period) < args.burst_seconds:
        return args.burst_rps
    return args.rps


async def one_request(client, url, stats, latencies, sem):
    start = time.perf_counter()
    try:
        r = await client.post(url, json={"prompt": random.choice(PROMPTS)})
        stats[f"http_{r.status_code}"] += 1
    except httpx.HTTPError as e:
        stats[type(e).__name__] += 1
    finally:
        latencies.append(time.perf_counter() - start)
        sem.release()


async def reporter(stats, latencies, start):
    while True:
        await asyncio.sleep(10)
        lat = sorted(latencies)
        latencies.clear()
        p50 = lat[len(lat) // 2] * 1000 if lat else 0
        p99 = lat[int(len(lat) * 0.99)] * 1000 if lat else 0
        print(f"[{time.monotonic() - start:6.0f}s] {dict(stats)} p50={p50:.0f}ms p99={p99:.0f}ms", flush=True)


async def main(args):
    sem = asyncio.Semaphore(args.max_inflight)
    stats: Counter = Counter()
    latencies: list[float] = []
    tasks: set[asyncio.Task] = set()
    # No keep-alive: a k8s Service balances per TCP *connection*, not per request.
    # Reused connections stay pinned to whichever pod they first reached, so one pod
    # took ~85% of traffic and pods started later got almost none. A fresh connection
    # per request makes the Service spread load evenly (handshake cost in-cluster: <1 ms).
    limits = httpx.Limits(max_connections=args.max_inflight, max_keepalive_connections=0)

    async with httpx.AsyncClient(timeout=args.timeout, limits=limits) as client:
        start = time.monotonic()
        rep = asyncio.create_task(reporter(stats, latencies, start))
        next_send = start
        while (now := time.monotonic()) - start < args.duration:
            if now < next_send:
                await asyncio.sleep(next_send - now)
            # Exponential gaps give Poisson arrivals, which look more like real traffic than a metronome.
            next_send += random.expovariate(current_rps(args, now - start))
            if sem.locked():
                stats["dropped"] += 1
                continue
            await sem.acquire()
            t = asyncio.create_task(one_request(client, args.url, stats, latencies, sem))
            tasks.add(t)
            t.add_done_callback(tasks.discard)
        await asyncio.gather(*tasks)
        rep.cancel()
    print(f"done: {dict(stats)}", flush=True)


if __name__ == "__main__":
    p = argparse.ArgumentParser()
    p.add_argument("--url", default="http://sim-service.harness.svc.cluster.local:8000/predict")
    p.add_argument("--mode", choices=["steady", "burst"], default="steady")
    p.add_argument("--rps", type=float, default=20)
    p.add_argument("--burst-rps", type=float, default=80)
    p.add_argument("--burst-seconds", type=float, default=30)
    p.add_argument("--period", type=float, default=120)
    p.add_argument("--duration", type=float, default=600)
    p.add_argument("--timeout", type=float, default=5)
    p.add_argument("--max-inflight", type=int, default=200)
    asyncio.run(main(p.parse_args()))
