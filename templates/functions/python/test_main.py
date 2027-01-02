import contextlib
import io
import json
import os
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import unittest
from unittest import mock
import urllib.error
import urllib.request

import main
from flyerbase import DRY_RUN_TYPE, DataAPI

HEADERS = {
    "ce-specversion": "1.0", "ce-id": "01MA26QH58CQ8NBNTF9KGEM51Z",
    "ce-source": "//flyerbase/projects/demo/envs/dev/databases/default",
    "ce-type": "dev.flyerbase.document.v1.created", "ce-subject": "documents/events/e1",
    "ce-authtype": "user", "ce-authid": "alice", "ce-hops": "0", "Content-Type": "application/json",
}


class FunctionTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.server = main.serve(0)
        cls.url = f"http://127.0.0.1:{cls.server.server_address[1]}/"
        threading.Thread(target=cls.server.serve_forever, daemon=True).start()

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()

    def post(self, body, headers=HEADERS):
        req = urllib.request.Request(self.url, data=body.encode(), headers=headers, method="POST")
        try:
            with urllib.request.urlopen(req) as resp:
                return resp.status
        except urllib.error.HTTPError as e:
            return e.code

    def test_acknowledges_event(self):
        self.assertEqual(self.post('{"new": {"title": "Jazz night"}}'), 204)

    def test_rejects_non_object_data(self):
        self.assertEqual(self.post('"just a string"'), 400)

    def test_rejects_non_cloudevent(self):
        self.assertEqual(self.post("{}", headers={"Content-Type": "application/json"}), 400)

    def test_lines_have_revision_and_trace(self):
        out = io.StringIO()
        trace = {"ce-traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"}
        with mock.patch.dict(os.environ, {"FLYERBASE_FUNCTION": "pay", "K_REVISION": "pay-00002"}), \
                contextlib.redirect_stdout(out):
            self.post('{"new": {}}', headers=HEADERS | trace)
            self.post('"text"', headers=HEADERS | trace)
            self.post('{"new": {}}')
        lines = [json.loads(line) for line in out.getvalue().splitlines()]
        self.assertEqual([[line.get(k) for k in ("severity", "message", "function", "revision", "trace_id")] for line in lines], [
            ["INFO", "event", "pay", "pay-00002", "4bf92f3577b34da6a3ce929d0e0e4736"],
            ["ERROR", "rejected", "pay", "pay-00002", "4bf92f3577b34da6a3ce929d0e0e4736"],
            ["INFO", "event", "pay", "pay-00002", None],
        ])


class FakeData(BaseHTTPRequestHandler):
    """A Data API that records every request."""
    calls = []

    def _record(self):
        n = int(self.headers.get("Content-Length", 0))
        FakeData.calls.append((self.command, self.path, dict(self.headers), self.rfile.read(n)))
        body = json.dumps({"path": "events/e1", "data": {"title": "Jazz night"}, "version": 3}).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    do_GET = do_POST = do_PATCH = do_PUT = do_DELETE = _record

    def log_message(self, *args):
        pass


def summarize(event, db):
    doc = db.get("events/e1")
    db.update("summaries/e1", {"title": doc["data"]["title"], "seen": True})


class DryRunTest(unittest.TestCase):
    def setUp(self):
        FakeData.calls = []
        self.data = ThreadingHTTPServer(("127.0.0.1", 0), FakeData)
        threading.Thread(target=self.data.serve_forever, daemon=True).start()
        api = DataAPI(f"http://127.0.0.1:{self.data.server_address[1]}", lambda: "tok")
        self.fn = main.serve(0, api=api, handler=summarize)
        threading.Thread(target=self.fn.serve_forever, daemon=True).start()
        self.url = f"http://127.0.0.1:{self.fn.server_address[1]}/"

    def tearDown(self):
        for srv in (self.fn, self.data):
            srv.shutdown()
            srv.server_close()

    def post(self, extra):
        req = urllib.request.Request(self.url, data=b"{}", headers={**HEADERS, **extra}, method="POST")
        with urllib.request.urlopen(req) as resp:
            return resp.status, resp.headers, resp.read()

    def test_dry_run_records_writes(self):
        status, headers, body = self.post({"ce-flyerbasedryrun": "true"})
        self.assertEqual(status, 200)
        self.assertEqual(headers["ce-type"], DRY_RUN_TYPE)
        writes = json.loads(body)["writes"]
        self.assertEqual([(w["method"], w["path"], w["updateMask"]) for w in writes],
                         [("PATCH", "summaries/e1", "seen,title")])
        self.assertEqual([c[0] for c in FakeData.calls], ["GET"])

    def test_dry_run_records_calls_outside(self):
        calls = []

        def pay(_event, db):
            if not db.outside("POST", "https://ledger.example/entries", {"cents": 1250}):
                calls.append(1)

        fn = main.serve(0, api=None, handler=pay)
        threading.Thread(target=fn.serve_forever, daemon=True).start()
        self.addCleanup(fn.server_close)
        self.addCleanup(fn.shutdown)
        self.url = f"http://127.0.0.1:{fn.server_address[1]}/"
        _, _, body = self.post({"ce-flyerbasedryrun": "true"})
        self.assertEqual(json.loads(body), {"writes": [], "calls": [
            {"method": "POST", "address": "https://ledger.example/entries", "body": {"cents": 1250}}]})
        self.assertEqual(calls, [])
        status, _, _ = self.post({})
        self.assertEqual((status, calls), (204, [1]))

    def test_live_run_writes_with_cause(self):
        status, _, _ = self.post({"ce-correlationid": "corr1", "ce-hops": "2"})
        self.assertEqual(status, 204)
        self.assertEqual([c[0] for c in FakeData.calls], ["GET", "PATCH"])
        _, path, headers, body = FakeData.calls[1]
        self.assertEqual(path, "/v1/documents/summaries/e1?updateMask=seen%2Ctitle")
        self.assertEqual(headers["Ce-Causationid"], HEADERS["ce-id"])
        self.assertEqual(headers["Ce-Correlationid"], "corr1")
        self.assertEqual(headers["Ce-Hops"], "2")
        self.assertEqual(headers["Authorization"], "Bearer tok")
        self.assertEqual(json.loads(body), {"title": "Jazz night", "seen": True})

    def test_writes_keep_types(self):
        at = {"at": "2026-05-01T10:00:00.000000Z"}
        types = {"at": "timestamp"}

        def copy(_event, db):
            db.set("copies/e1", at, types)
            db.update("copies/e2", at, types)

        api = DataAPI(f"http://127.0.0.1:{self.data.server_address[1]}", lambda: "tok")
        fn = main.serve(0, api=api, handler=copy)
        threading.Thread(target=fn.serve_forever, daemon=True).start()
        self.addCleanup(fn.server_close)
        self.addCleanup(fn.shutdown)
        self.url = f"http://127.0.0.1:{fn.server_address[1]}/"
        _, _, body = self.post({"ce-flyerbasedryrun": "true"})
        self.assertEqual(json.loads(body)["writes"], [
            {"method": "PUT", "path": "copies/e1", "body": at, "types": types},
            {"method": "PATCH", "path": "copies/e2", "updateMask": "at", "body": at, "types": types}])
        self.post({})
        self.assertEqual([(c[0], c[1], json.loads(c[3])) for c in FakeData.calls], [
            ("POST", "/v1/batch", {"writes": [{"op": "set", "path": "copies/e1", "data": at, "types": types}]}),
            ("POST", "/v1/batch", {"writes": [
                {"op": "update", "path": "copies/e2", "data": at, "types": types, "updateMask": ["at"]}]})])
        self.assertEqual(FakeData.calls[0][2]["Ce-Causationid"], HEADERS["ce-id"])


if __name__ == "__main__":
    unittest.main()
