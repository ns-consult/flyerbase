"""Prints "same" if two renders have the same spec for one object: KIND NAME FILE, and the
other render on stdin."""

import sys

import yaml

kind, name, other = sys.argv[1:]


def spec(text):
    return [d["spec"] for d in yaml.safe_load_all(text) if d and (d["kind"], d["metadata"]["name"]) == (kind, name)]


a, b = spec(sys.stdin), spec(open(other))
print("same" if a and a == b else f"different: {a}\n{b}")
