"""Open-loop load generator for the reference target. Runs until stopped.

Open loop: requests fire on a Poisson schedule whether or not earlier ones have
returned, so a slow service shows up as latency and errors instead of quietly
lowering the request rate (the "coordinated omission" problem of closed loops).

Prompts are 600-1200 characters of ticket-like text, like a short document to
classify; their length matters to the request filter rules in inference-api.
"""

import argparse
import asyncio
import random
import time
from collections import Counter

import httpx

WORDS = (
    "the customer reported that their invoice total looks wrong after the latest update please classify "
    "this ticket and summarize the main issue for the support team include order number shipping delay "
    "refund request product quality account access password reset billing cycle subscription renewal"
).split()


def prompt(lo: int, hi: int) -> str:
    target = random.randint(lo, hi)
    out, n = [], 0
    while n < target:
        # Roughly one token in twelve is an order or account number.
        w = str(random.randint(1000, 99999)) if random.random() < 0.08 else random.choice(WORDS)
        out.append(w)
        n += len(w) + 1
    return " ".join(out)[:target]


async def one(client, url, stats, latencies, sem, args):
    start = time.perf_counter()
    try:
        r = await client.post(url, json={"prompt": prompt(args.prompt_min, args.prompt_max)})
        stats[f"http_{r.status_code}"] += 1
    except httpx.HTTPError as e:
        stats[type(e).__name__] += 1
    finally:
        latencies.append(time.perf_counter() - start)
        sem.release()


async def reporter(stats, latencies):
    while True:
        await asyncio.sleep(30)
        lat = sorted(latencies)
        latencies.clear()
        p50 = lat[len(lat) // 2] * 1000 if lat else 0
        p99 = lat[int(len(lat) * 0.99)] * 1000 if lat else 0
        print(f"{dict(stats)} p50={p50:.0f}ms p99={p99:.0f}ms", flush=True)
        stats.clear()


async def main(args):
    sem = asyncio.Semaphore(args.max_inflight)
    stats: Counter = Counter()
    latencies: list[float] = []
    tasks: set[asyncio.Task] = set()
    # No keep-alive: a k8s Service balances per TCP connection, so reused
    # connections would pin most traffic to one pod.
    limits = httpx.Limits(max_connections=args.max_inflight, max_keepalive_connections=0)
    async with httpx.AsyncClient(timeout=args.timeout, limits=limits) as client:
        asyncio.create_task(reporter(stats, latencies))
        next_send = time.monotonic()
        while True:
            now = time.monotonic()
            if now < next_send:
                await asyncio.sleep(next_send - now)
            next_send += random.expovariate(args.rps)
            if sem.locked():
                stats["dropped"] += 1
                continue
            await sem.acquire()
            t = asyncio.create_task(one(client, args.url, stats, latencies, sem, args))
            tasks.add(t)
            t.add_done_callback(tasks.discard)


if __name__ == "__main__":
    p = argparse.ArgumentParser()
    p.add_argument("--url", required=True)
    p.add_argument("--rps", type=float, default=20)
    p.add_argument("--timeout", type=float, default=5)
    p.add_argument("--max-inflight", type=int, default=200)
    p.add_argument("--prompt-min", type=int, default=600)
    p.add_argument("--prompt-max", type=int, default=1200)
    asyncio.run(main(p.parse_args()))
