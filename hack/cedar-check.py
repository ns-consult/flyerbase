"""Validate every Cedar policy set in the repo against its schema.

A policy set is a directory holding exactly one `*.cedarschema`; every `*.cedar`
file below it is validated against that schema. Cedar files with no schema
above them fail the check, so new policies cannot skip validation.

    pip install -r hack/requirements-cedar.txt
    python hack/cedar-check.py [root ...]     # default: the whole repo
"""
import pathlib
import sys

import cedarpy

SKIP = {".git", ".venv", "node_modules"}


def files(root, pattern):
    return sorted(p for p in root.rglob(pattern) if not SKIP & set(p.parts))


def main(argv):
    roots = [pathlib.Path(a) for a in argv] or [pathlib.Path(".")]
    failed = 0
    covered = set()
    for root in roots:
        for schema_path in files(root, "*.cedarschema"):
            base = schema_path.parent
            policies = files(base, "*.cedar")
            covered.update(policies)
            if not policies:
                continue
            text = "\n".join(p.read_text() for p in policies)
            res = cedarpy.validate_policies(text, schema_path.read_text())
            if res.validation_passed:
                print(f"ok    {base} ({len(policies)} policy files)")
            else:
                failed += 1
                print(f"FAIL  {base}")
                for e in res.errors:
                    print(f"      {e}")
        for orphan in set(files(root, "*.cedar")) - covered:
            failed += 1
            print(f"FAIL  {orphan}: no *.cedarschema in this directory or above")
    if not covered:
        print("no Cedar policies found")
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
