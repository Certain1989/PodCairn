#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Choose native component qualification or admitted-component app qualification."""
import argparse
import importlib.util
import json
import re
from pathlib import Path
import subprocess
import sys

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
LOCK = HERE / "components.lock.json"
def load_component():
    spec = importlib.util.spec_from_file_location("podcairn_component_recipe", HERE / "component.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def pin_state(lock_path):
    consumer_spec = importlib.util.spec_from_file_location(
        "podcairn_component_consumer", HERE / "component-consumer.py")
    consumer = importlib.util.module_from_spec(consumer_spec)
    consumer_spec.loader.exec_module(consumer)
    raw = lock_path.read_bytes()
    value = json.loads(raw)
    if type(value) is not dict or consumer.canonical(value) + b"\n" != raw:
        raise ValueError("component lock is not canonical")
    if (set(value) == {"schema", "schema_version", "repository", "components"}
            and value.get("schema") == "org.podcairn.decoder-component-pins"
            and type(value.get("schema_version")) is int and value["schema_version"] == 1
            and value.get("repository") is None
            and value.get("components") == {"amd64": None, "arm64": None}):
        return False
    lock = consumer.read_lock(lock_path)
    pins = lock["components"]
    # A half-admitted or malformed lock is an error, never a reason to fall
    # back to the component construction route.
    for arch in sorted(consumer.ARCHES):
        consumer.pin_for(lock_path, arch)
    return True


def admitted_identity_matches(lock_path):
    consumer_spec = importlib.util.spec_from_file_location(
        "podcairn_component_consumer", HERE / "component-consumer.py")
    consumer = importlib.util.module_from_spec(consumer_spec)
    consumer_spec.loader.exec_module(consumer)
    lock = consumer.read_lock(lock_path)
    if lock["schema_version"] != 2:
        return False
    digests = load_component().identity_digests()
    return all((pin := consumer.pin_for(lock_path, arch))[key] == value
               for arch in sorted(consumer.ARCHES)
               for key, value in digests.items())


def route(lock_path, changed_paths, *, event="push", schedule="", refresh_component=False):
    if not pin_state(lock_path):
        return "pre-admission-component"
    if refresh_component:
        return "component-refresh"
    if event == "schedule":
        if schedule != "17 5 * * 1" or not admitted_identity_matches(lock_path):
            return "component-refresh"
        return "application"
    # Route from the exact immutable package identity recorded with each pin.
    # A PR may change recipe paths and still use the admitted route only when
    # both admitted platform packages already bind the current recipe/policy.
    if not admitted_identity_matches(lock_path):
        return "component-refresh"
    return "application"


def changed_paths(base, head):
    if (not re.fullmatch(r"[a-f0-9]{40}", base) or base == "0" * 40
            or not re.fullmatch(r"[a-f0-9]{40}", head) or head == "0" * 40):
        return None
    raw = subprocess.check_output(
        ["git", "diff", "--name-only", "--no-renames", "-z", base, head, "--"],
        cwd=ROOT, timeout=30)
    return tuple(path.decode("utf-8", "strict") for path in raw.split(b"\0") if path)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--lock", type=Path, default=LOCK)
    parser.add_argument("--base", default="")
    parser.add_argument("--head", default="")
    parser.add_argument("--event", default="push")
    parser.add_argument("--schedule", default="")
    parser.add_argument("--refresh-component", action="store_true")
    parser.add_argument("--paths", nargs="*", help="explicit paths for local synthetic routing tests")
    args = parser.parse_args()
    try:
        paths = args.paths if args.paths is not None else changed_paths(args.base, args.head)
        if paths is None and args.event not in {"schedule", "workflow_dispatch"}:
            print("component-refresh" if pin_state(args.lock) else "pre-admission-component")
            return
        print(route(args.lock, paths or (), event=args.event, schedule=args.schedule,
                    refresh_component=args.refresh_component))
    except (OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError) as error:
        raise SystemExit("qualification route failed closed (" + type(error).__name__ + ")") from None


if __name__ == "__main__":
    main()
