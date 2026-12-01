"""Fail closed when a vulnerability database has no recent update."""
import datetime
import json
import sys


def require_recent(data, field, now):
    try:
        updated = datetime.datetime.fromisoformat(data[field])
        if updated.tzinfo is None or updated.utcoffset() is None:
            raise ValueError("missing time zone")
        updated = updated.astimezone(datetime.timezone.utc)
    except (KeyError, TypeError, ValueError, OverflowError):
        raise ValueError("vulnerability database timestamp missing or malformed") from None
    age = now - updated
    if age < datetime.timedelta(0) or age > datetime.timedelta(days=7):
        reason = "future-dated" if age < datetime.timedelta(0) else "older than seven days"
        raise ValueError(f"vulnerability database {reason}: updated={updated.isoformat()}, checked={now.isoformat()}")
    return updated


if __name__ == "__main__":
    try:
        with open(sys.argv[1], encoding="utf-8") as f:
            data = json.load(f)
        updated = require_recent(data, sys.argv[2] if len(sys.argv) > 2 else "modified",
                                 datetime.datetime.now(datetime.timezone.utc))
    except (OSError, ValueError) as e:
        if isinstance(e, ValueError) and str(e).startswith("vulnerability database "):
            raise SystemExit(str(e)) from None
        raise SystemExit("vulnerability database metadata missing or malformed") from None
    print("Vulnerability database updated:", updated.isoformat())
