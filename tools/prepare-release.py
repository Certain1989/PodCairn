#!/usr/bin/env python3
"""Download and verify one owner-selected successful canonical Validate run.

No registry or release writes. The caller must provide a trusted checkout and
an Actions read token. All inputs are validated before use in API paths.
"""
import hashlib
from datetime import datetime
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import zipfile
import runpy
import shutil

REPO = "Certain1989/PodCairn"
REPO_ID = 1476064868
WORKFLOW = ".github/workflows/validate.yaml"
SHARD_COUNT = runpy.run_path(str(Path(__file__).with_name("race-shard.py")))["SHARD_COUNT"]
RACE_JOBS = {f"race ({i})" for i in range(SHARD_COUNT)}
PLATFORMS = {f"({runner}, {arch})" for runner, arch in
             (("ubuntu-24.04", "amd64"), ("ubuntu-24.04-arm", "arm64"))}
NATIVE_JOBS = {f"qualification {platform}" for platform in PLATFORMS}
APPLICATION_JOBS = {f"application-qualification {platform}" for platform in PLATFORMS}
CORE_JOBS = {"classify", "source-check", "source-security", "check", "candidate", "deep", "race-compile",
             *RACE_JOBS, "filesystem (ext4)", "filesystem (xfs)",
             *(f"image-smoke {platform}" for platform in PLATFORMS)}
# JOBS remains the pre-admission path for existing qualification fixtures.
JOBS = CORE_JOBS | NATIVE_JOBS
ALL_JOBS = CORE_JOBS | NATIVE_JOBS | APPLICATION_JOBS
LIMIT = 128 * 1024 * 1024
SOURCE_LIMIT = 321 * 1024 * 1024
SOURCE_MEMBERS = {"native-runtime-source.tar": SOURCE_LIMIT, "native-advisories.json": 128 * 1024,
                  "native-source-record.json": 128 * 1024}


class PreflightError(ValueError):
    pass


def require(condition, message):
    if not condition:
        raise PreflightError(message)


def inputs(tag, revision, run, attempt, index, archive):
    for value, pattern in ((tag, r"v(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)"),
                           (revision, r"[a-f0-9]{40}"), (run, r"[1-9][0-9]{0,19}"),
                           (attempt, r"[1-9][0-9]{0,8}"), (index, r"sha256:[a-f0-9]{64}"),
                           (archive, r"[a-f0-9]{64}")):
        require(len(value) <= 80 and re.fullmatch(pattern, value), "invalid release input")


def release_version(tag, source=Path(".")):
    version = (source / "pkg/podcairn/VERSION").read_text(encoding="ascii")
    require(version == tag[1:] + "\n", "version tag does not match application version")


def context(env, revision):
    require(env.get("GITHUB_REPOSITORY") == REPO and env.get("GITHUB_REPOSITORY_ID") == str(REPO_ID)
            and env.get("GITHUB_REF") == "refs/heads/main" and env.get("GITHUB_SHA") == revision
            and env.get("GITHUB_EVENT_NAME") == "workflow_dispatch"
            and env.get("GITHUB_ACTOR") == "Certain1989"
            and env.get("GITHUB_TRIGGERING_ACTOR") == "Certain1989"
            and env.get("GITHUB_RUN_ATTEMPT") == "1", "release requires an original owner dispatch on exact main")


def manual_context(env, identity):
    require(env.get("GITHUB_ACTIONS") != "true" and identity.get("id") == 142095853
            and identity.get("login") == "Certain1989", "manual publication requires the authenticated owner")


def api(path, repo=REPO):
    # gh handles authenticated API redirects; no signed download URL is logged.
    return json.loads(subprocess.check_output(["gh", "api", "--hostname", "github.com", f"repos/{repo}/{path}"], timeout=30))


def paginated(path, field, repo=REPO):
    # The API's total_count describes the full collection, not the current page.
    pages = json.loads(subprocess.check_output(["gh", "api", "--hostname", "github.com", "--paginate", "--slurp",
                                                f"repos/{repo}/{path}"], timeout=60))
    require(isinstance(pages, list) and pages, "missing paginated API response")
    total = pages[0]["total_count"]
    require(type(total) is int and 0 <= total <= 1000 and all(p["total_count"] == total for p in pages),
            "inconsistent or excessive API inventory")
    records = [record for page in pages for record in page[field]]
    require(len(records) == total, "incomplete paginated API inventory")
    return {"total_count": total, field: records}


def refs(tag, revision, get=api):
    main = get("git/ref/heads/main")["object"]
    require(main["type"] == "commit" and main["sha"] == revision, "main changed")
    obj = get(f"git/ref/tags/{tag}")["object"]
    # Support annotated and lightweight tags; reject nested/other object types.
    if obj["type"] == "tag":
        obj = get(f"git/tags/{obj['sha']}")["object"]
    require(obj["type"] == "commit" and obj["sha"] == revision, "version tag does not identify exact main")


def validate_run(r, revision, run, attempt):
    require(r["id"] == int(run) and r["run_attempt"] == int(attempt)
            and r["repository"]["id"] == REPO_ID and r["head_repository"]["id"] == REPO_ID
            and r["path"] == WORKFLOW and r["event"] in ("push", "schedule", "workflow_dispatch")
            and r["head_branch"] == "main" and r["head_sha"] == revision
            and r["status"] == "completed" and r["conclusion"] == "success", "unqualified validation run")
    if r["event"] == "workflow_dispatch":
        require(r.get("actor", {}).get("login") == "Certain1989" and r.get("triggering_actor", {}).get("login") == "Certain1989",
                "canonical dispatch requires owner identity")


def job_inventory(payload, revision, run, attempt):
    jobs = payload["jobs"]
    require(payload["total_count"] == len(jobs) and len(jobs) <= 100, "incomplete job inventory")
    require(all(j.get("run_id") == int(run) and j.get("run_attempt") == int(attempt)
                and j.get("head_sha") == revision and type(j.get("id")) is int
                and j["id"] > 0 for j in jobs), "job origin does not match approved run attempt")
    require(len({j["id"] for j in jobs}) == len(jobs), "duplicate job identity")
    names = [j["name"] for j in jobs]
    actual = set(names) - {"maintenance-incident"}
    require(len(names) == len(set(names)) and actual in (
        ALL_JOBS, CORE_JOBS | NATIVE_JOBS | {"application-qualification"},
        CORE_JOBS | APPLICATION_JOBS | {"qualification"}),
        "missing or duplicate qualification job; use a fresh complete Validate dispatch")
    require({name for name in names if name.startswith("race (")} == RACE_JOBS,
            "race qualification inventory changed")
    return {j["name"]: j for j in jobs}


def timestamp(value):
    require(isinstance(value, str) and re.fullmatch(r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z", value),
            "missing or malformed qualification timestamp")
    try:
        return datetime.fromisoformat(value.removesuffix("Z") + "+00:00")
    except ValueError:
        raise PreflightError("invalid qualification timestamp") from None


def fresh_successes(jobs, required, start, end):
    require(start <= end, "invalid qualification attempt interval")
    for name in sorted(required):
        job = jobs[name]
        require(job["status"] == "completed" and job["conclusion"] == "success",
                "required qualification job not successful: " + name)
        require(start <= timestamp(job.get("started_at")) <= timestamp(job.get("completed_at")) <= end,
                "inherited or out-of-interval qualification job: " + name + "; re-run all jobs")


def validate_jobs(payload, revision, run, attempt, record, *, release=False):
    validate_run(record, revision, run, attempt)
    jobs = job_inventory(payload, revision, run, attempt)
    required = qualification_job_set(jobs)
    if release:
        require(required == CORE_JOBS | APPLICATION_JOBS, "release requires admitted-component application qualification")
    fresh_successes(jobs, required, timestamp(record.get("run_started_at")), timestamp(record.get("updated_at")))


def require_latest_component_reconstruction(admitted_revisions, get_runs=paginated, get_jobs=paginated):
    """Reject a failed refresh for this admitted source identity.

    A freshly admitted package carries its own independently verified native
    reconstruction receipt. A monthly run is an additional refresh outcome
    only when it targets that exact producer revision; unrelated runs cannot
    satisfy or invalidate the current identity.
    """
    require(type(admitted_revisions) is set and admitted_revisions and
            all(re.fullmatch(r"[a-f0-9]{40}", item) for item in admitted_revisions),
            "missing admitted component reconstruction identity")
    runs = get_runs("actions/workflows/validate.yaml/runs?event=schedule&per_page=100", "workflow_runs")
    monthly = [run for run in runs["workflow_runs"]
               if run.get("display_title") == "Validate monthly component reconstruction"
               and run.get("head_sha") in admitted_revisions]
    if not monthly:
        return None  # The exact pinned package evidence is the first/current reconstruction.
    latest = max(monthly, key=lambda run: run.get("run_number", 0))
    require(latest.get("path") == WORKFLOW and latest.get("head_branch") == "main"
            and latest.get("repository", {}).get("id") == REPO_ID
            and latest.get("head_repository", {}).get("id") == REPO_ID,
            "latest component reconstruction has an unexpected origin")
    run, attempt = str(latest.get("id", "")), str(latest.get("run_attempt", ""))
    payload = get_jobs(f"actions/runs/{run}/jobs?per_page=100", "jobs")
    validate_jobs(payload, latest.get("head_sha"), run, attempt, latest)
    jobs = {job["name"]: job for job in payload["jobs"]}
    require(all(jobs[name].get("conclusion") == "success" for name in NATIVE_JOBS),
            "latest component reconstruction did not qualify both native architectures")
    return latest


def qualification_job_set(jobs):
    def complete(name, conclusion):
        job = jobs.get(name, {})
        return job.get("status") == "completed" and job.get("conclusion") == conclusion

    def skipped(matrix, family):
        # GitHub evaluates job-level if before expanding the matrix.
        if family in jobs:
            return not (matrix & jobs.keys()) and complete(family, "skipped")
        return all(complete(name, "skipped") for name in matrix)

    native_ok = all(complete(name, "success") for name in NATIVE_JOBS)
    app_ok = all(complete(name, "success") for name in APPLICATION_JOBS)
    native_skipped = skipped(NATIVE_JOBS, "qualification")
    app_skipped = skipped(APPLICATION_JOBS, "application-qualification")
    require((native_ok and app_skipped) or (app_ok and native_skipped),
            "qualification route must complete exactly one construction family")
    return CORE_JOBS | (NATIVE_JOBS if native_ok else APPLICATION_JOBS)


def validate_active_attempt(record, payload, revision, run, attempt, event, repo_id):
    # The aggregate is itself still running. All required predecessor jobs
    # must have completed inside this attempt before this check started.
    require(record.get("id") == int(run) and record.get("run_attempt") == int(attempt)
            and record.get("head_sha") == revision and record.get("repository", {}).get("id") == repo_id
            and record.get("path") == WORKFLOW and record.get("event") == event
            and event in ("push", "pull_request", "schedule", "workflow_dispatch")
            and record.get("status") == "in_progress", "active qualification attempt origin mismatch")
    jobs = job_inventory(payload, revision, run, attempt)
    check = jobs["check"]
    require(check.get("status") == "in_progress" and check.get("conclusion") is None,
            "aggregate job is not executing in this attempt")
    required = qualification_job_set(jobs) - {"check"}
    if event == "pull_request":
        require(jobs["deep"]["status"] == "completed" and jobs["deep"]["conclusion"] == "skipped",
                "unexpected PR deep qualification result")
        required -= {"deep"}
    fresh_successes(jobs, required, timestamp(record.get("run_started_at")), timestamp(check.get("started_at")))


def check_attempt(env):
    repo, repo_id = env["GITHUB_REPOSITORY"], env["GITHUB_REPOSITORY_ID"]
    revision, run, attempt = env["EXPECTED_REVISION"], env["GITHUB_RUN_ID"], env["GITHUB_RUN_ATTEMPT"]
    require(re.fullmatch(r"[A-Za-z0-9_-]+/[A-Za-z0-9_.-]+", repo)
            and re.fullmatch(r"[a-f0-9]{40}", revision)
            and all(re.fullmatch(r"[1-9][0-9]{0,19}", value) for value in (repo_id, run, attempt)),
            "invalid qualification identity")
    path = f"actions/runs/{run}/attempts/{attempt}"
    validate_active_attempt(api(path, repo), paginated(path + "/jobs?per_page=100", "jobs", repo),
                            revision, run, attempt, env["GITHUB_EVENT_NAME"], int(repo_id))
    print("Complete fresh qualification job origins verified")


def select_artifacts(payload, revision, run, attempt, sources=False, components=False):
    records = payload["artifacts"]
    require(payload["total_count"] == len(records) and len(records) <= 1000, "incomplete artifact inventory")
    require(all(type(a.get("id")) is int and a["id"] > 0 for a in records)
            and len({a["id"] for a in records}) == len(records), "invalid or duplicate artifact identity")
    names = {f"candidate-oci-{revision}-{attempt}": ("podcairn.oci.tar", LIMIT),
             **{f"scan-evidence-{arch}-{revision}-{attempt}": (f"{arch}.json", 16384)
                for arch in ("amd64", "arm64")},
             **{f"sbom-evidence-{arch}-{revision}-{attempt}": (f"{arch}-sboms.json", 12 * 1024 * 1024)
                for arch in ("amd64", "arm64")}}
    if sources:
        names = {f"native-source-{revision}-{attempt}": (None, SOURCE_LIMIT + 256 * 1024),
                 **{f"native-ffmpeg-source-{arch}-{revision}-{attempt}": (f"ffmpeg-{arch}-source.tar.gz", 32 * 1024 * 1024)
                    for arch in ("amd64", "arm64")}}
    if components:
        names = {f"application-component-{arch}-{revision}-{attempt}": (f"{arch}.tar", 768 * 1024 * 1024)
                 for arch in ("amd64", "arm64")}
    result = []
    for name, (member, cap) in names.items():
        matches = [a for a in records if a["name"] == name]
        require(len(matches) == 1, "missing or ambiguous release artifact")
        a = matches[0]
        origin = a.get("workflow_run")
        require(type(origin) is dict and origin.get("id") == int(run)
                and origin.get("repository_id") == REPO_ID and origin.get("head_repository_id") == REPO_ID
                and origin.get("head_branch") == "main" and origin.get("head_sha") == revision,
                "artifact origin does not match approved validation run")
        require(type(a["id"]) is int and a["id"] > 0 and not a["expired"]
                and type(a["size_in_bytes"]) is int and 0 < a["size_in_bytes"] <= cap + 65536
                and re.fullmatch(r"sha256:[a-f0-9]{64}", a.get("digest", "")), "invalid artifact metadata")
        result.append((a, member, cap))
    return result


def extract_members(zpath, metadata, members):
    require(zpath.stat().st_size == metadata["size_in_bytes"], "artifact ZIP size mismatch")
    with zpath.open("rb") as f:
        require("sha256:" + hashlib.file_digest(f, "sha256").hexdigest() == metadata["digest"], "artifact ZIP checksum mismatch")
    with zipfile.ZipFile(zpath) as z:
        entries = z.infolist()
        require(len(entries) == len(members) and {e.filename for e in entries} == set(members), "unexpected artifact ZIP contents")
        require(all(0 < e.file_size <= members[e.filename][0] and not e.is_dir() for e in entries), "invalid artifact member size")
        for entry in entries:
            with z.open(entry) as src, members[entry.filename][1].open("xb") as dst:
                shutil.copyfileobj(src, dst, length=256 * 1024)  # CRC checked; no path extraction


def extract(zpath, metadata, member, cap, target):
    extract_members(zpath, metadata, {member: (cap, target)})


def main(args):
    mode, tag, revision, run, attempt, index, archive, work = args
    require(mode in ("prepare", "recheck", "manual-prepare", "manual-recheck"), "invalid operation")
    inputs(tag, revision, run, attempt, index, archive)
    if mode.startswith("manual-"):
        identity = json.loads(subprocess.check_output(["gh", "api", "--hostname", "github.com", "user"], timeout=30))
        manual_context(os.environ, identity)
        require(subprocess.check_output(["git", "remote", "get-url", "origin"], text=True).strip().removesuffix(".git")
                == f"https://github.com/{REPO}", "manual publication requires canonical source origin")
    else:
        context(os.environ, revision)
    release_version(tag)
    # The release gate cannot be satisfied by an empty or partially admitted lock.
    route = runpy.run_path(str(Path(__file__).with_name("decoder") / "qualification-route.py"))
    require(route["pin_state"](route["LOCK"]), "release requires complete admitted component pins")
    refs(tag, revision)
    validate_run(api(f"actions/runs/{run}"), revision, run, attempt)
    path = f"actions/runs/{run}/attempts/{attempt}"
    validate_jobs(paginated(path + "/jobs?per_page=100", "jobs"), revision, run, attempt, api(path), release=True)
    require(subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip() == revision,
            "checkout mismatch")
    require(not subprocess.check_output(["git", "status", "--porcelain", "--untracked-files=all"]).strip(),
            "release checkout is not clean")
    if mode.endswith("recheck"):
        return
    notes = Path(f"docs/releases/{tag}.md")
    require(notes.is_file() and not notes.is_symlink() and 0 < notes.stat().st_size <= 65536, "missing versioned release notes")
    work = Path(work)
    work.mkdir(mode=0o700)
    scans = work / "scans"
    scans.mkdir(mode=0o700)
    artifacts = paginated(f"actions/runs/{run}/artifacts?per_page=100", "artifacts")
    for a, member, cap in select_artifacts(artifacts, revision, run, attempt):
        zpath = work / (member + ".zip")
        with zpath.open("xb") as f:
            subprocess.run(["gh", "api", "--hostname", "github.com", f"repos/{REPO}/actions/artifacts/{a['id']}/zip"], stdout=f, check=True, timeout=180)
        target = (work if member.endswith(".tar") else scans) / member
        extract(zpath, a, member, cap, target)
        zpath.unlink()
    image = work / "podcairn.oci.tar"
    require(hashlib.sha256(image.read_bytes()).hexdigest() == archive, "owner-approved archive digest mismatch")
    with (work / "inspection.txt").open("x") as f:
        subprocess.run([sys.executable, "-B", "tools/inspect-oci.py", str(image), index, revision,
                        "--origin", f"https://github.com/{REPO}", "--decoder-component", "admitted"], stdout=f, check=True)
    subprocess.run([sys.executable, "-B", "tools/release-scan-evidence.py", "check", str(scans),
                    str(work / "inspection.txt"), revision, index, archive], check=True)
    for arch in ("amd64", "arm64"):
        receipt = json.loads((scans / f"{arch}.json").read_text())
        require((receipt["run_id"], receipt["run_attempt"]) == (run, attempt), "receipt does not match approved run attempt")
    subprocess.run([sys.executable, "-B", "tools/release-sbom.py", "check-admitted", str(scans),
                    str(work / "inspection.txt"), str(work / "sboms")], check=True)
    sources = work / "sources"
    runtime = sources / "runtime"
    runtime.mkdir(parents=True, mode=0o700)
    for a, member, cap in select_artifacts(artifacts, revision, run, attempt, sources=True):
        zpath = work / "source-artifact.zip"
        with zpath.open("xb") as f:
            subprocess.run(["gh", "api", "--hostname", "github.com", f"repos/{REPO}/actions/artifacts/{a['id']}/zip"], stdout=f, check=True, timeout=300)
        if member is None:
            extract_members(zpath, a, {name: (limit, runtime / name) for name, limit in SOURCE_MEMBERS.items()})
        else:
            extract(zpath, a, "ffmpeg-source.tar.gz", cap, sources / member)
        zpath.unlink()
    components = work / "components"
    components.mkdir(mode=0o700)
    for a, member, cap in select_artifacts(artifacts, revision, run, attempt, components=True):
        arch = member.removesuffix(".tar")
        zpath, rootfs = work / "component-artifact.zip", work / member
        with zpath.open("xb") as f:
            subprocess.run(["gh", "api", "--hostname", "github.com", f"repos/{REPO}/actions/artifacts/{a['id']}/zip"], stdout=f, check=True, timeout=300)
        extract(zpath, a, "application-component.tar", cap, rootfs)
        zpath.unlink()
        pin = json.loads(subprocess.check_output([sys.executable, "-B", "tools/decoder/component-consumer.py", "resolve", "--arch", arch], timeout=30))
        subprocess.run([sys.executable, "-B", "tools/decoder/component-consumer.py", "stage-rootfs", str(rootfs), str(work / (arch + "-staged")),
                        "--arch", arch, "--manifest-sha256", pin["manifest_sha256"], "--package-output", str(components / arch)], check=True)
        rootfs.unlink()
        # The independently downloaded source artifact must be the same bytes.
        require((sources / f"ffmpeg-{arch}-source.tar.gz").read_bytes() == (components / arch / "ffmpeg-source.tar.gz").read_bytes(),
                "admitted component and source artifact differ")
    subprocess.run([sys.executable, "-B", "tools/release-sources.py", "bind-admitted-release", str(work), str(components), revision, run, attempt, index, archive], check=True)
    binding = json.loads((work / "sources" / "native-source-binding.json").read_text())
    require_latest_component_reconstruction(
        {record["revision"] for record in binding["component_qualification"].values()})
    print("Exact approved validation artifact, scan receipts, SBOMs and corresponding sources verified")


if __name__ == "__main__":
    try:
        if sys.argv[1:] == ["check-attempt"]:
            check_attempt(os.environ)
        else:
            main(sys.argv[1:])
    except PreflightError as e:
        raise SystemExit(str(e)) from None
    except (ValueError, KeyError, TypeError, OSError, zipfile.BadZipFile, subprocess.SubprocessError) as e:
        raise SystemExit(f"Release preflight failed ({type(e).__name__})") from None
