"""A small Flyerbase client for functions: the Data API with the workload's
token and the trigger's causality headers, and dry-run deliveries.
See docs/functions.md#dry-run. Standard library only."""
import json
import os
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

DRY_RUN_EXTENSION = "flyerbasedryrun"
"""Set by the dispatcher on events mirrored to a candidate revision."""
DRY_RUN_TYPE = "dev.flyerbase.function.v1.dryrun"
"""The type of the event a function answers a dry run with."""


def is_dry_run(event):
    """Whether event is a mirrored delivery whose writes must be recorded, not made."""
    return str(event.get_extension(DRY_RUN_EXTENSION) or "").lower() in ("true", "1")


class HTTPError(Exception):
    """An error response from a Flyerbase API."""

    def __init__(self, status, message):
        super().__init__(f"{status}: {message}")
        self.status = status


def _request(method, url, body=None, headers=None, timeout=10):
    data = None if body is None else body if isinstance(body, bytes) else json.dumps(body).encode()
    req = urllib.request.Request(url, data=data, headers=headers or {}, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            return resp.status, resp.read()
    except urllib.error.HTTPError as e:
        return e.code, e.read()


def workload_token(auth_url, sa_token_file):
    """The workload's token: a Kubernetes service account token exchanged at
    the Auth API (RFC 8693), cached until a minute before it expires."""
    lock = threading.Lock()
    cache = {"token": "", "expires": 0.0}

    def token():
        with lock:
            if cache["token"] and time.time() < cache["expires"]:
                return cache["token"]
            with open(sa_token_file, encoding="utf-8") as f:
                subject = f.read().strip()
            form = urllib.parse.urlencode({
                "grant_type": "urn:ietf:params:oauth:grant-type:token-exchange",
                "subject_token": subject,
                "subject_token_type": "urn:ietf:params:oauth:token-type:jwt",
            }).encode()
            status, body = _request("POST", f"{auth_url}/v1/token", form,
                                    {"Content-Type": "application/x-www-form-urlencoded"})
            if status != 200:
                raise HTTPError(status, f"token exchange: {body.decode(errors='replace')}")
            out = json.loads(body)
            cache["token"] = out["access_token"]
            cache["expires"] = time.time() + max(0, out.get("expires_in", 300) - 60)
            return cache["token"]

    return token


def cause_of(event):
    """The causality headers for a write made in reaction to event: same
    correlation id, the event as cause, its hops, taint and approval. The
    Data API refuses the write if they don't fit the chain."""
    h = {"Ce-Correlationid": event.get_id(), "Ce-Causationid": event.get_id(), "Ce-Hops": "0"}
    for ext, header in (("correlationid", "Ce-Correlationid"), ("hops", "Ce-Hops"),
                        ("taint", "Ce-Taint"), ("approvalid", "Ce-Approvalid")):
        v = event.get_extension(ext)
        if v not in (None, ""):
            h[header] = str(v)
    return h


class DataAPI:
    """The Data API at base_url. Call for_event once per delivery."""

    def __init__(self, base_url, token):
        self.base_url = base_url.rstrip("/")
        self.token = token

    @classmethod
    def from_env(cls, env=None):
        """From FLYERBASE_DATA_URL and either a fixed FLYERBASE_TOKEN (local
        runs) or the projected service account token exchanged at
        FLYERBASE_AUTH_URL. None without a Data API URL."""
        env = os.environ if env is None else env
        base = env.get("FLYERBASE_DATA_URL")
        if not base:
            return None
        fixed = env.get("FLYERBASE_TOKEN")
        token = (lambda: fixed) if fixed else workload_token(
            env.get("FLYERBASE_AUTH_URL", "").rstrip("/"),
            env.get("FLYERBASE_SA_TOKEN_FILE", "/var/run/secrets/flyerbase/token"))
        return cls(base, token)

    def for_event(self, event):
        """The client for one delivery of event."""
        return Data(self, event)


class Data:
    """The Data API as seen from one delivery: writes carry the event as
    their cause, and in a dry run they are recorded instead of sent."""

    def __init__(self, api, event):
        self.api = api
        self.cause = cause_of(event)
        self.dry_run = is_dry_run(event)
        self.writes = []
        self.calls = []

    def get(self, path):
        """Reads a document; None when there is none. Its "types", if it has
        any, name the values in "data" that are not plain JSON, such as
        {"createdAt": "timestamp"}. Give them to set to keep them."""
        status, body = self._call("GET", f"/v1/documents/{path}")
        return None if status == 404 else json.loads(body)

    def set(self, path, fields, types=None):
        """Replaces or creates the document at path. types names the values
        that are not plain JSON, as a document's "types" do; without it a time
        becomes a plain text."""
        w = {"method": "PUT", "path": path, "body": fields}
        self._write({**w, "types": types} if types else w)

    def update(self, path, fields, types=None):
        """Sets the given fields of the document at path and leaves the rest.
        types is as in set, for the given fields only."""
        w = {"method": "PATCH", "path": path, "updateMask": ",".join(sorted(fields)), "body": fields}
        self._write({**w, "types": types} if types else w)

    def delete(self, path):
        """Deletes the document at path."""
        self._write({"method": "DELETE", "path": path})

    def outside(self, method, address, body=None):
        """For a call that changes something in another service, such as a
        payment. In a dry run it records the call and returns True: skip it
        then. Otherwise it does nothing and returns False. A rollout and a
        replay compare what was recorded, so put in body (a dict) all that
        matters, such as the amount, and leave secrets out of both."""
        if self.dry_run:
            call = {"method": method, "address": address}
            self.calls.append(call if body is None else {**call, "body": body})
        return self.dry_run

    def _write(self, w):
        if self.dry_run:
            self.writes.append(w)
            return
        mask = w.get("updateMask")
        if w.get("types"):
            # Only a batch takes the types of values, so this goes as a batch of one.
            one = {"op": "set", "path": w["path"], "data": w["body"], "types": w["types"]}
            if w["method"] == "PATCH":
                one.update(op="update", updateMask=mask.split(","))
            status, _ = self._call("POST", "/v1/batch", {"writes": [one]})
        else:
            query = "?" + urllib.parse.urlencode({"updateMask": mask}) if mask else ""
            status, _ = self._call(w["method"], f"/v1/documents/{w['path']}{query}", w.get("body"))
        if status == 404:
            raise HTTPError(404, f"{w['method']} {w['path']}: not found")

    def _call(self, method, path, body=None):
        if self.api is None:
            raise RuntimeError("flyerbase: FLYERBASE_DATA_URL is not set")
        url = self.api.base_url + path
        headers = {} if method == "GET" else dict(self.cause)
        headers["Authorization"] = f"Bearer {self.api.token()}"
        if body is not None:
            headers["Content-Type"] = "application/json"
        status, out = _request(method, url, body, headers)
        if status >= 300 and status != 404:
            raise HTTPError(status, f"{method} {path}: {out.decode(errors='replace')}")
        return status, out
