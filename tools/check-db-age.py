"""Fail closed when a vulnerability database has no recent update."""
import datetime
import json
import sys

with open(sys.argv[1], encoding="utf-8") as f:
    updated = datetime.datetime.fromisoformat(json.load(f)[sys.argv[2] if len(sys.argv) > 2 else "modified"])
now = datetime.datetime.now(datetime.timezone.utc)
if not datetime.timedelta(0) <= now - updated <= datetime.timedelta(days=7):
    raise SystemExit("vulnerability database missing, future-dated or older than seven days")
print("Vulnerability database updated:", updated.isoformat())
