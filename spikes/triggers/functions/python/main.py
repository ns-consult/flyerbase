"""A Python event function: the standard library HTTP server plus the
CloudEvents SDK. It knows nothing about NATS, Knative or the dispatcher."""
import json
import os
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from cloudevents.core.bindings.http import HTTPMessage, from_http_event

attempts: dict[str, int] = {}
lock = threading.Lock()


class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        try:
            ev = from_http_event(HTTPMessage(
                headers={k.lower(): v for k, v in self.headers.items()}, body=body))
        except Exception as e:  # malformed event: permanent failure
            self.send_response(400)
            self.end_headers()
            self.wfile.write(str(e).encode())
            return
        data = ev.get_data() if isinstance(ev.get_data(), dict) else {}
        mode = (data.get("new") or {}).get("mode", "ok")
        with lock:
            attempts[ev.get_id()] = attempts.get(ev.get_id(), 0) + 1
            n = attempts[ev.get_id()]
        status = 200
        if mode == "5xx":
            status = 500
        elif mode == "4xx":
            status = 422
        elif mode == "flaky" and n <= 2:
            status = 503
        elif mode == "slow":
            time.sleep(2)
        lat = (time.time() - ev.get_time().timestamp()) * 1000
        line = json.dumps({"fn": "python", "svc": os.environ.get("K_SERVICE"), "id": ev.get_id(),
                          "type": ev.get_type(), "subject": ev.get_subject(),
                          "lat_ms": round(lat, 3), "status": status, "seen": n})
        with lock:  # one writer at a time, so log lines never interleave
            print(line, flush=True)
        self.send_response(status)
        self.end_headers()

    def log_message(self, *args):
        pass


ThreadingHTTPServer(("", int(os.environ.get("PORT", "8080"))), Handler).serve_forever()
