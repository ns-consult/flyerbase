"""Calls run_code on flyerbase-sandbox from inside the cluster (hack/e2e.sh).

Usage: sandbox-probe.py allowed|refused
allowed: the call must succeed, and the program must find itself under
gVisor, with no network and no service account token.
refused: the broker's NetworkPolicy must keep this pod out.
"""
import json
import sys
import time
import urllib.error
import urllib.request

URL = "http://flyerbase-sandbox:8080/mcp"
PROGRAM = """
import os, socket
print("kernel", open("/proc/version").read().strip())
for host, port in (("1.1.1.1", 80), ("kubernetes.default.svc", 443), ("flyerbase-data", 8080)):
    try:
        socket.create_connection((host, port), timeout=3)
        print("OPEN", host)
    except OSError as e:
        print("blocked", host, type(e).__name__)
print("token", os.path.exists("/var/run/secrets/kubernetes.io/serviceaccount/token"))
print("uid", os.getuid())
"""


def call():
    body = json.dumps({"jsonrpc": "2.0", "id": 1, "method": "tools/call",
                       "params": {"name": "run_code", "arguments": {"language": "python", "code": PROGRAM}}}).encode()
    req = urllib.request.Request(URL, body, {"Content-Type": "application/json",
                                             "Accept": "application/json, text/event-stream"})
    with urllib.request.urlopen(req, timeout=90) as res:
        return json.load(res)["result"]


def main(mode):
    # NetworkPolicy reaches the CNI some seconds after a pod starts.
    time.sleep(15)
    last = None
    for _ in range(10):
        try:
            result = call()
        except (urllib.error.URLError, OSError) as e:
            last = e
            if mode == "refused":
                time.sleep(2)
                continue
            time.sleep(3)
            continue
        if mode == "refused":
            sys.exit(f"FAIL: reached the broker without being the tool proxy: {result}")
        if result.get("isError"):
            sys.exit(f"FAIL: run_code error: {result}")
        out = result["structuredContent"]["stdout"]
        print(out)
        problems = []
        if "gvisor" not in out.lower():
            problems.append("not running under gVisor")
        if "OPEN" in out:
            problems.append("sandbox reached the network")
        if "token True" in out:
            problems.append("service account token mounted")
        if problems:
            sys.exit("FAIL: " + ", ".join(problems))
        print("PASS: ran under gVisor with no network and no token")
        return
    if mode == "refused":
        print(f"PASS: refused ({last})")
        return
    sys.exit(f"FAIL: could not reach the broker: {last}")


if __name__ == "__main__":
    main(sys.argv[1])
