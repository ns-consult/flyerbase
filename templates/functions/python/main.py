"""A Flyerbase event function in Python: a standard library HTTP server that
receives CloudEvents. Replace handle with your logic. See docs/functions.md."""
import contextvars
import json
import os
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from cloudevents.core.bindings.http import HTTPMessage, from_http_event
from cloudevents.core.exceptions import BaseCloudEventException

from flyerbase import DRY_RUN_TYPE, Data, DataAPI

_log_lock = threading.Lock()
_trace_id = contextvars.ContextVar("trace_id", default=None)


def log(message, severity="INFO", **fields):
    """Writes one JSON line with the fields that log services read; the lock keeps
    threaded writes from interleaving. While handle runs, a line also has the trace
    of the write that the event is about."""
    if _trace_id.get():
        fields.update(trace_id=_trace_id.get())
    fields.update(message=message, severity=severity, project=os.environ.get("FLYERBASE_PROJECT"), env=os.environ.get("FLYERBASE_ENV"),
                  function=os.environ.get("FLYERBASE_FUNCTION"), revision=os.environ.get("K_REVISION"))
    line = json.dumps(fields, default=str)
    with _log_lock:
        print(line, file=sys.stdout, flush=True)


class Rejected(Exception):
    """Raise to dead-letter the event (HTTP 400)."""


def handle(event, db):
    """Runs once per delivery. Delivery is at least once, so make it safe to
    repeat for the same event id. Return to acknowledge, raise Rejected to
    dead-letter, raise anything else to retry later.

    Write back through db: its writes carry the event as their cause, and
    when the event is a dry run (a rollout mirroring events to a candidate)
    they are recorded, not sent. Before a call that changes something
    elsewhere, such as a payment, ask db.outside and skip the call if it says
    True."""
    data = event.get_data()
    if not isinstance(data, dict):
        raise Rejected("expected JSON object data")
    log("event", id=event.get_id(), type=event.get_type(), subject=event.get_subject(),
        by=event.get_extension("authid"), hops=event.get_extension("hops"), dry_run=db.dry_run,
        new=data.get("new"))


class Handler(BaseHTTPRequestHandler):
    api = None
    fn = staticmethod(handle)

    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        try:
            event = from_http_event(HTTPMessage(
                headers={k.lower(): v for k, v in self.headers.items()}, body=body))
        except (BaseCloudEventException, ValueError) as e:  # not a valid CloudEvent
            log("malformed", "ERROR", err=str(e))
            self.send_response(400)
            self.end_headers()
            return
        # One thread serves one connection, which can bring more than one event.
        trace = str(event.get_extension("traceparent") or "").split("-")
        _trace_id.set(trace[1] if len(trace) >= 4 else None)
        db = Data(self.api, event)
        try:
            self.fn(event, db)
        except Rejected as e:
            log("rejected", "ERROR", err=str(e))
            self.send_response(400)
            self.end_headers()
            return
        except Exception as e:  # pylint: disable=broad-except
            log("failed", "ERROR", err=repr(e))
            self.send_response(500)
            self.end_headers()
            return
        if not db.dry_run:
            self.send_response(204)
            self.end_headers()
            return
        # A dry run that succeeded answers with the writes and the calls to other
        # services that handle would have made.
        answer = {"writes": db.writes}
        if db.calls:
            answer["calls"] = db.calls
        body = json.dumps(answer).encode()
        self.send_response(200)
        for k, v in (("ce-specversion", "1.0"), ("ce-id", event.get_id()), ("ce-source", event.get_source()),
                     ("ce-type", DRY_RUN_TYPE), ("ce-subject", event.get_subject())):
            if v:
                self.send_header(k, v)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


def serve(port, api=None, handler=None):
    """An HTTP server for handler (default handle), writing through api
    (default from the FLYERBASE_* environment)."""
    attrs = {"api": api if api is not None else DataAPI.from_env()}
    if handler is not None:
        attrs["fn"] = staticmethod(handler)
    return ThreadingHTTPServer(("", port), type("FunctionHandler", (Handler,), attrs))


if __name__ == "__main__":
    serve(int(os.environ.get("PORT", "8080"))).serve_forever()
