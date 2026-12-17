"""Read function log lines on stdin; print per-service delivery and latency.

Latency is event time (set just before the commit) to function receipt, for
the first delivery of each event. dup counts extra deliveries of an event the
function had already accepted (at-least-once redelivery); retries after a
failure status are not counted as duplicates."""
import collections
import json
import sys

expect = int(sys.argv[1]) if len(sys.argv) > 1 else 0
first = collections.defaultdict(dict)
dups = collections.Counter()
dec = json.JSONDecoder()


def records(stream):
    # Concurrent writers can glue two JSON lines together; split them again.
    for line in stream:
        i = line.find("{")
        while i != -1:
            try:
                r, end = dec.raw_decode(line, i)
            except ValueError:
                break
            yield r
            i = line.find("{", end)


for r in records(sys.stdin):
    if "svc" not in r:
        continue
    svc, eid = r["svc"], r["id"]
    if eid in first[svc]:
        if first[svc][eid][1] < 300:
            dups[svc] += 1
        continue
    first[svc][eid] = (r["lat_ms"], r["status"])


def pct(v, p):
    return v[min(len(v) - 1, int(round(p / 100 * (len(v) - 1))))]


print(f"{'service':16} {'got':>5} {'miss':>5} {'dup':>4} {'p50':>7} {'p95':>7} {'p99':>7} {'max':>8}  (ms)")
for svc in sorted(first):
    v = sorted(x[0] for x in first[svc].values())
    miss = expect - len(v) if expect else 0
    print(f"{svc:16} {len(v):5} {miss:5} {dups[svc]:4} {pct(v, 50):7.1f} {pct(v, 95):7.1f} "
          f"{pct(v, 99):7.1f} {v[-1]:8.1f}")
