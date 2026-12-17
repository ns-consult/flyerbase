"""A Flyerbase event function in Python: a standard library HTTP server that
receives CloudEvents. Replace handle with your logic. See docs/functions.md."""
import json
import os
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from cloudevents.core.bindings.http import HTTPMessage, from_http_event
from cloudevents.core.exceptions import BaseCloudEventException

_log_lock = threading.Lock()


def log(**fields):
    """Writes one JSON line; the lock keeps threaded writes from interleaving."""
    fields.update(project=os.environ.get("FLYERBASE_PROJECT"), env=os.environ.get("FLYERBASE_ENV"),
                  function=os.environ.get("FLYERBASE_FUNCTION"))
    line = json.dumps(fields, default=str)
    with _log_lock:
        print(line, file=sys.stdout, flush=True)


class Rejected(Exception):
    """Raise to dead-letter the event (HTTP 400)."""


def handle(event):
    """Runs once per delivery. Delivery is at least once, so make it safe to
    repeat for the same event id. Return to acknowledge, raise Rejected to
    dead-letter, raise anything else to retry later."""
    data = event.get_data()
    if not isinstance(data, dict):
        raise Rejected("expected JSON object data")
    log(msg="event", id=event.get_id(), type=event.get_type(), subject=event.get_subject(),
        by=event.get_extension("authid"), hops=event.get_extension("hops"), new=data.get("new"))


class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        try:
            event = from_http_event(HTTPMessage(
                headers={k.lower(): v for k, v in self.headers.items()}, body=body))
        except (BaseCloudEventException, ValueError) as e:  # not a valid CloudEvent
            log(msg="malformed", err=str(e))
            self.send_response(400)
            self.end_headers()
            return
        try:
            handle(event)
            status = 204
        except Rejected as e:
            log(msg="rejected", err=str(e))
            status = 400
        except Exception as e:  # pylint: disable=broad-except
            log(msg="failed", err=repr(e))
            status = 500
        self.send_response(status)
        self.end_headers()

    def log_message(self, *args):
        pass


def serve(port):
    return ThreadingHTTPServer(("", port), Handler)


if __name__ == "__main__":
    serve(int(os.environ.get("PORT", "8080"))).serve_forever()
