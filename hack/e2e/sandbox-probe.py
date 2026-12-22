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
import os, socket, threading
print("kernel", open("/proc/version").read().strip())
# By address, so a dropped DNS query cannot eat the run's time.
for host, port in (("1.1.1.1", 80), ("10.96.0.1", 443)):
    try:
        socket.create_connection((host, port), timeout=3)
        print("OPEN", host)
    except OSError as e:
        print("blocked", host, type(e).__name__)
found = []
def lookup():
    try:
        found.append(socket.getaddrinfo("kubernetes.default.svc", 443))
    except OSError:
        pass
t = threading.Thread(target=lookup, daemon=True)
t.start()
t.join(5)
print("OPEN dns" if found else "blocked dns")
print("token", os.path.exists("/var/run/secrets/kubernetes.io/serviceaccount/token"))
print("uid", os.getuid())
"""


def call(timeout):
    body = json.dumps({"jsonrpc": "2.0", "id": 1, "method": "tools/call",
                       "params": {"name": "run_code", "arguments": {"language": "python", "code": PROGRAM, "timeoutSeconds": 60}}}).encode()
    req = urllib.request.Request(URL, body, {"Content-Type": "application/json",
                                             "Accept": "application/json, text/event-stream"})
    with urllib.request.urlopen(req, timeout=timeout) as res:
        return json.load(res)["result"]


def main(mode):
    # NetworkPolicy reaches the CNI some seconds after a pod starts.
    time.sleep(15)
    last = None
    # A refused pod's packets may be dropped rather than rejected: wait
    # briefly each time.
    timeout, tries = (5, 3) if mode == "refused" else (90, 10)
    for _ in range(tries):
        try:
            result = call(timeout)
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
            sys.exit("FAIL: " + ", ".join(problems) + f"\nresult: {result}")
        print("PASS: ran under gVisor with no network and no token")
        return
    if mode == "refused":
        print(f"PASS: refused ({last})")
        return
    sys.exit(f"FAIL: could not reach the broker: {last}")


if __name__ == "__main__":
    main(sys.argv[1])
