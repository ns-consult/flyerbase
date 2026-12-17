"""Validate the spike policies against the schema and run the test cases.

    pip install cedarpy==4.12.2
    python spikes/cedar-rules/run.py
"""
import json
import pathlib
import sys

import cedarpy

HERE = pathlib.Path(__file__).parent
DEFAULT_NOW = "2026-12-17T12:00:00Z"


def uid(s):
    t, i = s.split("::", 1)
    return {"type": t, "id": i}


def main():
    schema = (HERE / "schema.cedarschema").read_text()
    policies = "\n".join(p.read_text() for p in sorted((HERE / "policies").glob("*.cedar")))
    entities = json.loads((HERE / "fixtures.json").read_text())["entities"]
    failed = 0

    v = cedarpy.validate_policies(policies, schema)
    if not v.validation_passed:
        for e in v.errors:
            print("schema error:", e)
        return 1
    print("schema validation: ok")

    for c in json.loads((HERE / "cases.json").read_text()):
        ctx = {"now": {"__extn": {"fn": "datetime", "arg": c.get("now", DEFAULT_NOW)}}}
        ctx.update(c.get("ctx", {}))
        req = {"principal": uid(c["p"]), "action": {"type": "Action", "id": c["a"]},
               "resource": uid(c["r"]), "context": ctx}
        res = cedarpy.is_authorized(req, policies, entities, schema=schema)
        got = res.decision.value if hasattr(res.decision, "value") else str(res.decision)
        ok = got == c["expect"]
        failed += not ok
        print(f"{'ok  ' if ok else 'FAIL'} rule {c['rule']:>2}  {c['name']}: {got}"
              + ("" if ok else f" (expected {c['expect']}; errors {res.diagnostics.errors})"))

    failed += partial_eval_check(policies, entities, schema)
    print(f"\n{'all passed' if not failed else f'{failed} failed'}")
    return 1 if failed else 0


def partial_eval_check(policies, entities, schema):
    """Rule 8 as a filter: leave the resource unknown and expect a residual
    that mentions `published`, which the Data API would turn into WHERE published."""
    # Partial evaluation takes surface-syntax uids; the resource is left out (unknown).
    req = {"principal": 'Guest::"anonymous"', "action": 'Action::"list"',
           "context": {"limit": 20, "now": {"__extn": {"fn": "datetime", "arg": DEFAULT_NOW}}}}
    # The schema matters: without it Action entities are missing and partial
    # evaluation treats the action itself as unknown.
    res = cedarpy.is_authorized_partial(req, policies, entities, schema=schema)
    # Drop residuals that simplified to `when { false }`; they can never apply.
    live = {k: v for k, v in res.residuals.items()
            if not all(c.get("body") == {"Value": False} for c in v.get("conditions", []))}
    residuals = json.dumps(live)
    ok = res.decision.name == "NoDecision" and "published" in residuals
    print(f"{'ok  ' if ok else 'FAIL'} rule  8  partial eval leaves a residual on `published`: "
          f"{res.decision.name}, live residuals: {sorted(v['annotations'].get('id', k) for k, v in live.items())}")
    if "-v" in sys.argv:
        print(json.dumps(live, indent=1))
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
