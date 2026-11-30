#!/usr/bin/env python3
"""Deduplicate fixed maintenance incidents; never copy arbitrary logs into issues."""
import json
import subprocess
import sys

REPO = "Certain1989/PodCairn"
KEYS = {"validation": "Scheduled validation requires attention",
        "inventory": "Dependency inventory requires attention"}


def plan(issues, key, status):
    if key not in KEYS or status not in ("pass", "fail"):
        raise ValueError("invalid incident state")
    marker = f"<!-- podcairn-maintenance:{key} -->"
    found = [x for x in issues if "pull_request" not in x and x.get("title") == KEYS[key]
             and (x.get("body") or "").startswith(marker + "\n")
             and x.get("user", {}).get("login") == "github-actions[bot]"]
    if len(found) > 1:
        raise ValueError("duplicate maintenance incidents; reconcile manually")
    if found:
        number = found[0]["number"]
        if type(number) is not int or number < 1:
            raise ValueError("invalid incident ID")
        return ("close", number) if status == "pass" else ("keep", number)
    return ("create", None) if status == "fail" else ("none", None)


def main(key, status, run):
    if not run.isdecimal():
        raise ValueError("invalid run ID")
    pages = json.loads(subprocess.check_output(["gh", "api", "--paginate", "--slurp",
                                              f"repos/{REPO}/issues?state=open&per_page=100"]))
    action, number = plan([x for page in pages for x in page], key, status)
    link = f"https://github.com/{REPO}/actions/runs/{run}"
    if action == "create":
        body = f"<!-- podcairn-maintenance:{key} -->\n\nA scheduled maintenance check requires review. See [the workflow run]({link}). No vulnerability reachability conclusion is implied."
        subprocess.run(["gh", "issue", "create", "--repo", REPO, "--title", KEYS[key], "--body", body], check=True)
    elif action == "close":
        subprocess.run(["gh", "issue", "close", str(number), "--repo", REPO,
                        "--comment", f"The scheduled check recovered: {link}"], check=True)
    print("Maintenance incident:", action)


if __name__ == "__main__":
    main(*sys.argv[1:])
