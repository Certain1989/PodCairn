#!/usr/bin/env python3
"""Deduplicate fixed maintenance incidents; never copy arbitrary logs into issues."""
import json
import re
import urllib.parse
import subprocess
import sys

REPO = "Certain1989/PodCairn"
REPO_ID = 1476064868
WORKFLOWS = {"validation": "validate.yaml", "inventory": "maintenance.yaml"}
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
        return ("close", number) if status == "pass" else ("update", number)
    return ("create", None) if status == "fail" else ("none", None)


def eligible(run, key):
    return (run.get("head_branch") == "main"
            and run.get("path") == ".github/workflows/" + WORKFLOWS[key]
            and run.get("repository", {}).get("id") == REPO_ID
            and run.get("head_repository", {}).get("id") == REPO_ID
            and (run.get("event") == "schedule" or
                 (key == "inventory" and run.get("event") == "workflow_dispatch"
                  and run.get("actor", {}).get("login") == "Certain1989"
                  and run.get("triggering_actor", {}).get("login") == "Certain1989")))


def current_evidence(current, completed, key, run, attempt):
    if not (eligible(current, key) and current.get("id") == int(run)
            and current.get("run_attempt") == int(attempt)
            and type(current.get("run_number")) is int):
        raise ValueError("unqualified maintenance incident source")
    if completed.get("total_count") != len(completed.get("workflow_runs", [])):
        raise ValueError("incomplete recent maintenance run inventory")
    for other in completed["workflow_runs"]:
        if (eligible(other, key) and other.get("status") == "completed"
                and other.get("conclusion") in ("success", "failure")
                and other["run_number"] > current["run_number"]):
            return False
    return True


def api(path):
    return json.loads(subprocess.check_output(["gh", "api", path], timeout=30))


def main(key, status, run, attempt):
    if key not in WORKFLOWS or status not in ("pass", "fail") or not run.isdecimal() or not attempt.isdecimal():
        raise ValueError("invalid incident state or run ID")
    current = api(f"repos/{REPO}/actions/runs/{run}")
    created = current["created_at"]
    if not re.fullmatch(r"20\d\d-\d\d-\d\dT\d\d:\d\d:\d\dZ", created):
        raise ValueError("invalid maintenance run timestamp")
    query = urllib.parse.urlencode({"branch": "main", "status": "completed", "created": ">=" + created, "per_page": 100})
    completed = api(f"repos/{REPO}/actions/workflows/{WORKFLOWS[key]}/runs?{query}")
    if not current_evidence(current, completed, key, run, attempt):
        print("Maintenance incident: newer completed qualification supersedes this run")
        return
    pages = json.loads(subprocess.check_output(["gh", "api", "--paginate", "--slurp",
                                              f"repos/{REPO}/issues?state=open&per_page=100"]))
    action, number = plan([x for page in pages for x in page], key, status)
    link = f"https://github.com/{REPO}/actions/runs/{run}/attempts/{attempt}"
    if action in ("create", "update"):
        body = f"<!-- podcairn-maintenance:{key} -->\n\nA scheduled maintenance check requires review. See [the workflow run]({link}). No vulnerability reachability conclusion is implied."
        if action == "create":
            subprocess.run(["gh", "issue", "create", "--repo", REPO, "--title", KEYS[key], "--body", body], check=True)
        else:
            subprocess.run(["gh", "issue", "edit", str(number), "--repo", REPO, "--body", body], check=True)
    elif action == "close":
        subprocess.run(["gh", "issue", "close", str(number), "--repo", REPO,
                        "--comment", f"The scheduled check recovered: {link}"], check=True)
    print("Maintenance incident:", action)


if __name__ == "__main__":
    main(*sys.argv[1:])
