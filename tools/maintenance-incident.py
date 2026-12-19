#!/usr/bin/env python3
"""Report fixed maintenance incidents; never copy arbitrary logs into reports.

With repository issues enabled, one deduplicated issue tracks each incident
key. Otherwise the result is written to the job summary and an incident
record for upload as a workflow artifact.
"""
import json
import os
from pathlib import Path
import re
import urllib.parse
import subprocess
import sys

REPO = "Certain1989/PodCairn"
REPO_ID = 1476064868
WORKFLOWS = {"validation": "validate.yaml", "validation-security": "validate.yaml",
             "inventory": "maintenance.yaml", "inventory-advisory": "maintenance.yaml"}
KEYS = {"validation": "Scheduled validation requires attention",
        "validation-security": "Scheduled security qualification requires attention",
        "inventory": "Dependency inventory requires attention",
        "inventory-advisory": "Embedded dependency advisories require review"}
REASONS = {"validation": "Full functional/deep qualification failed; inspect the failed jobs.",
           "validation-security": "Weekly security qualification failed; distinguish scan findings, unavailable evidence and runtime qualification failures in the job results.",
           "inventory": "Dependency monitoring evidence is incomplete or unavailable; inspect the availability job.",
           "inventory-advisory": "An embedded dependency advisory matched; review applicability. This is not a reachability conclusion."}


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
                 (key.startswith("inventory") and run.get("event") == "workflow_dispatch"
                  and run.get("actor", {}).get("login") == "Certain1989"
                  and run.get("triggering_actor", {}).get("login") == "Certain1989")))


def current_evidence(current, completed, key, run, attempt, relevant=lambda other, key: True):
    if not (eligible(current, key) and current.get("id") == int(run)
            and current.get("run_attempt") == int(attempt)
            and type(current.get("run_number")) is int):
        raise ValueError("unqualified maintenance incident source")
    if completed.get("total_count") != len(completed.get("workflow_runs", [])):
        raise ValueError("incomplete recent maintenance run inventory")
    for other in completed["workflow_runs"]:
        if (eligible(other, key) and other.get("status") == "completed"
                and other.get("conclusion") in ("success", "failure")
                and other["run_number"] > current["run_number"] and relevant(other, key)):
            return False
    return True


def api(path):
    return json.loads(subprocess.check_output(["gh", "api", path], timeout=30))


def job_evidence(payload, run, key):
    jobs = payload["jobs"]
    if payload["total_count"] != len(jobs) or len({j["id"] for j in jobs}) != len(jobs):
        raise ValueError("incomplete maintenance job inventory")
    if any(j.get("run_id") != run["id"] or j.get("run_attempt") != run["run_attempt"]
           or j.get("head_sha") != run["head_sha"] for j in jobs):
        raise ValueError("maintenance job origin mismatch")
    def outcome(name):
        matches = [j for j in jobs if j["name"] == name]
        if len(matches) != 1:
            return None
        j = matches[0]
        return j["conclusion"] if j["status"] == "completed" else None
    if key.startswith("validation"):
        status = outcome("check")
        if status not in ("success", "failure"):
            return None
        # The classifier's display name is event-derived, not result-derived.
        # A failed monthly classifier also skips race-compile, so the compiler
        # result cannot distinguish the two schedules in current workflows.
        witnesses = [j["name"] for j in jobs if j["name"] in ("classify", "classify-security")]
        if len(witnesses) > 1:
            raise ValueError("ambiguous validation schedule witness")
        if witnesses:
            category = "validation-security" if witnesses[0] == "classify-security" else "validation"
        else:
            # Historical runs before the classifier had an independent compiler
            # job; only weekly runs deliberately skipped it. Do not infer a
            # category from absent or ambiguous historical compiler evidence.
            compiler = outcome("race-compile")
            if compiler == "skipped":
                category = "validation-security"
            elif compiler in ("success", "failure", "cancelled"):
                category = "validation"
            else:
                raise ValueError("missing validation schedule evidence")
        if key != category:
            return None
    else:
        status = outcome("advisory" if key == "inventory-advisory" else "availability")
    return {"success": "pass", "failure": "fail"}.get(status)


def paginated(path, field, limit=1000):
    # gh follows each Link rel="next"; total_count is the whole collection.
    pages = json.loads(subprocess.check_output(["gh", "api", "--paginate", "--slurp", f"repos/{REPO}/{path}"],
                                               timeout=60))
    if not isinstance(pages, list) or not pages:
        raise ValueError("missing paginated API response")
    total = pages[0].get("total_count")
    if type(total) is not int or not 0 <= total <= limit or any(p.get("total_count") != total for p in pages):
        raise ValueError("inconsistent or excessive API inventory")
    records = [record for page in pages for record in page[field]]
    if len(records) != total:
        raise ValueError("incomplete paginated API inventory")
    return {"total_count": total, field: records}


def relevant_run(run, key):
    payload = paginated(f"actions/runs/{run['id']}/attempts/{run['run_attempt']}/jobs?per_page=100", "jobs")
    return job_evidence(payload, run, key) is not None


def main(key, status, run, attempt):
    if key not in WORKFLOWS or status not in ("pass", "fail") or not run.isdecimal() or not attempt.isdecimal():
        raise ValueError("invalid incident state or run ID")
    current = api(f"repos/{REPO}/actions/runs/{run}")
    created = current["created_at"]
    if not re.fullmatch(r"20\d\d-\d\d-\d\dT\d\d:\d\d:\d\dZ", created):
        raise ValueError("invalid maintenance run timestamp")
    query = urllib.parse.urlencode({"branch": "main", "status": "completed", "created": ">=" + created, "per_page": 100})
    completed = paginated(f"actions/workflows/{WORKFLOWS[key]}/runs?{query}", "workflow_runs")
    if not current_evidence(current, completed, key, run, attempt, relevant_run):
        print("Maintenance incident: newer completed qualification supersedes this run")
        return
    link = f"https://github.com/{REPO}/actions/runs/{run}/attempts/{attempt}"
    repository = api(f"repos/{REPO}")
    if repository.get("id") != REPO_ID or type(repository.get("has_issues")) is not bool:
        raise ValueError("unexpected repository metadata")
    if not repository["has_issues"]:
        record_incident(key, status, link, os.environ)
        return
    pages = json.loads(subprocess.check_output(["gh", "api", "--paginate", "--slurp",
                                              f"repos/{REPO}/issues?state=open&per_page=100"], timeout=30))
    action, number = plan([x for page in pages for x in page], key, status)
    publish_incident(key, action, number, link)
    print("Maintenance incident:", action)


def record_incident(key, status, link, env):
    """Report without issues: job summary plus a fixed-format artifact record."""
    if key not in KEYS or status not in ("pass", "fail"):
        raise ValueError("invalid incident state")
    text = (f"### {KEYS[key]}\n\n{REASONS[key]} See [the workflow run]({link}).\n" if status == "fail"
            else f"### {KEYS[key]}: recovered\n\nThe scheduled check passed: {link}\n")
    summary = env.get("GITHUB_STEP_SUMMARY")
    if summary:
        with open(summary, "a", encoding="utf-8") as f:
            f.write(text)
    directory = env.get("INCIDENT_DIR")
    if directory:
        Path(directory).mkdir(mode=0o700, exist_ok=True)
        record = {"key": key, "title": KEYS[key], "status": status, "reason": REASONS[key], "run": link}
        with open(Path(directory) / f"maintenance-incident-{key}.json", "x", encoding="utf-8") as f:
            json.dump(record, f, indent=2, sort_keys=True)
            f.write("\n")
    print(f"Maintenance incident: {status} recorded in the job summary (repository issues disabled)")


def publish_incident(key, action, number, link):
    # Do not retry an ambiguous issue write blindly: it may have succeeded
    # before the response was lost. Re-run reporting with fresh issue state.
    try:
        if action in ("create", "update"):
            body = f"<!-- podcairn-maintenance:{key} -->\n\n{REASONS[key]} See [the workflow run]({link})."
            if action == "create":
                subprocess.run(["gh", "issue", "create", "--repo", REPO, "--title", KEYS[key], "--body", body], check=True, timeout=30)
            else:
                subprocess.run(["gh", "issue", "edit", str(number), "--repo", REPO, "--body", body], check=True, timeout=30)
        elif action == "close":
            subprocess.run(["gh", "issue", "close", str(number), "--repo", REPO,
                            "--comment", f"The scheduled check recovered: {link}"], check=True, timeout=30)
    except (subprocess.SubprocessError, OSError):
        raise RuntimeError(f"Maintenance incident publication failed ({key}, {action}); "
                           "inspect this job and re-run reporting against fresh issue state") from None


if __name__ == "__main__":
    main(*sys.argv[1:])
