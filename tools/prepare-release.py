#!/usr/bin/env python3
"""Download and verify one owner-selected successful canonical Validate run.

No registry or release writes. The caller must provide a trusted checkout and
an Actions read token. All inputs are validated before use in API paths.
"""
import hashlib
from datetime import datetime, timedelta
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import zipfile
import stat
import runpy
import tempfile

REPO = "Certain1989/PodCairn"
REPO_ID = 1476064868
WORKFLOW = ".github/workflows/validate.yaml"
SHARD_COUNT = runpy.run_path(str(Path(__file__).with_name("race-shard.py")))["SHARD_COUNT"]
RACE_JOBS = {f"race ({i})" for i in range(SHARD_COUNT)}
PLATFORMS = {f"({runner}, {arch})" for runner, arch in
             (("ubuntu-24.04", "amd64"), ("ubuntu-24.04-arm", "arm64"))}
NATIVE_JOBS = {f"qualification {platform}" for platform in PLATFORMS}
CORE_JOBS = {"classify", "source-check", "source-security", "check", "candidate", "deep", "race-compile",
             *RACE_JOBS, "filesystem (ext4)", "filesystem (xfs)",
             *(f"image-smoke {platform}" for platform in PLATFORMS)}
JOBS = CORE_JOBS | NATIVE_JOBS
SKIPPED_MATRIX_FAMILIES = {
    "race": RACE_JOBS,
    "filesystem": {"filesystem (ext4)", "filesystem (xfs)"},
    "qualification": NATIVE_JOBS,
    "image-smoke": {f"image-smoke {platform}" for platform in PLATFORMS},
}
LIMIT = 128 * 1024 * 1024
SOURCE_ARTIFACT = runpy.run_path(str(Path(__file__).with_name("decoder") / "source-artifact.py"))
SOURCE_MEMBERS = SOURCE_ARTIFACT["specification"]()
SOURCE_ARTIFACT_LIMIT = sum(cap for cap, _ in SOURCE_MEMBERS.values())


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
    require(env.get("GITHUB_ACTIONS") == "true"
            and env.get("GITHUB_WORKFLOW_REF") == f"{REPO}/.github/workflows/release.yaml@refs/heads/main"
            and env.get("GITHUB_WORKFLOW_SHA") == revision
            and env.get("GITHUB_REPOSITORY") == REPO and env.get("GITHUB_REPOSITORY_ID") == str(REPO_ID)
            and env.get("GITHUB_REF") == "refs/heads/main" and env.get("GITHUB_SHA") == revision
            and env.get("GITHUB_EVENT_NAME") == "workflow_dispatch"
            and env.get("GITHUB_ACTOR") == "Certain1989"
            and env.get("GITHUB_TRIGGERING_ACTOR") == "Certain1989"
            and env.get("GITHUB_RUN_ATTEMPT") == "1", "release requires an original owner dispatch on exact main")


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


def job_inventory(payload, revision, run, attempt, *, weekly=False):
    jobs = payload["jobs"]
    require(payload["total_count"] == len(jobs) and len(jobs) <= 100, "incomplete job inventory")
    require(all(j.get("run_id") == int(run) and j.get("run_attempt") == int(attempt)
                and j.get("head_sha") == revision and type(j.get("id")) is int
                and j["id"] > 0 for j in jobs), "job origin does not match approved run attempt")
    require(len({j["id"] for j in jobs}) == len(jobs), "duplicate job identity")
    names = [j["name"] for j in jobs]
    actual = set(names) - {"maintenance-incident"}
    expected = JOBS
    if weekly:
        expected = (JOBS - {"classify"}) | {"classify-security"}
        for marker, members in SKIPPED_MATRIX_FAMILIES.items():
            if marker in actual:
                expected = (expected - members) | {marker}
    require(len(names) == len(set(names)) and actual == expected,
            "missing, unexpected or duplicate qualification job; use a fresh complete Validate dispatch")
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
    fresh_successes(jobs, required, timestamp(record.get("run_started_at")), timestamp(record.get("updated_at")))


def qualification_job_set(jobs):
    def complete(name, conclusion):
        job = jobs.get(name, {})
        return job.get("status") == "completed" and job.get("conclusion") == conclusion

    native_ok = all(complete(name, "success") for name in NATIVE_JOBS)
    require(native_ok, "both native producer and application construction jobs must succeed")
    return CORE_JOBS | NATIVE_JOBS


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


def validate_weekly_active_attempt(record, payload, revision, run, attempt, repo_id):
    require(record.get("id") == int(run) and record.get("run_attempt") == int(attempt)
            and record.get("head_sha") == revision and record.get("repository", {}).get("id") == repo_id
            and record.get("path") == WORKFLOW and record.get("event") == "schedule"
            and record.get("status") == "in_progress", "weekly security attempt origin mismatch")
    jobs = job_inventory(payload, revision, run, attempt, weekly=True)
    check = jobs["check"]
    require(check.get("status") == "in_progress" and check.get("conclusion") is None,
            "weekly aggregate job is not executing in this attempt")
    successful = {"classify-security", "source-security"}
    # Inventory validation already requires exactly one representation of each
    # skipped matrix family, including a collapsed job-level skip.
    skipped = set(jobs) - successful - {"check", "maintenance-incident"}
    for name in successful:
        require(jobs[name].get("status") == "completed" and jobs[name].get("conclusion") == "success",
                "weekly required job is not successful: " + name)
    for name in skipped:
        require(jobs[name].get("status") == "completed" and jobs[name].get("conclusion") == "skipped",
                "unexpected weekly job result: " + name)
    fresh_successes(jobs, successful, timestamp(record.get("run_started_at")),
                    timestamp(check.get("started_at")))


def check_attempt(env):
    repo, repo_id = env["GITHUB_REPOSITORY"], env["GITHUB_REPOSITORY_ID"]
    revision, run, attempt = env["EXPECTED_REVISION"], env["GITHUB_RUN_ID"], env["GITHUB_RUN_ATTEMPT"]
    require(re.fullmatch(r"[A-Za-z0-9_-]+/[A-Za-z0-9_.-]+", repo)
            and re.fullmatch(r"[a-f0-9]{40}", revision)
            and all(re.fullmatch(r"[1-9][0-9]{0,19}", value) for value in (repo_id, run, attempt)),
            "invalid qualification identity")
    path = f"actions/runs/{run}/attempts/{attempt}"
    record = api(path, repo)
    payload = paginated(path + "/jobs?per_page=100", "jobs", repo)
    if env.get("GITHUB_EVENT_NAME") == "schedule" and env.get("GITHUB_EVENT_SCHEDULE") == "17 5 * * 1":
        validate_weekly_active_attempt(record, payload, revision, run, attempt, int(repo_id))
        # A fresh source scan is useful but does not refresh the admitted
        # builder, executor and distributed component inventories. Until the
        # complete security scope is available, weekly admission fails closed.
        raise PreflightError("complete admitted inventory required for weekly security qualification")
    else:
        validate_active_attempt(record, payload, revision, run, attempt, env["GITHUB_EVENT_NAME"], int(repo_id))
    print("Complete fresh qualification job origins verified")


def select_artifacts(payload, revision, run, attempt, sources=False):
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
        names = {f"native-source-{revision}-{attempt}": (None, SOURCE_ARTIFACT_LIMIT),
                 **{f"native-ffmpeg-source-{arch}-{revision}-{attempt}": (f"ffmpeg-{arch}-source.tar.gz", 32 * 1024 * 1024)
                    for arch in ("amd64", "arm64")}}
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
        require(all(0 < e.file_size <= members[e.filename][0] and not e.is_dir()
                    and stat.S_IFMT(e.external_attr >> 16) in (0, stat.S_IFREG)
                    for e in entries), "invalid or nonregular artifact member")
        for entry in entries:
            with z.open(entry) as src, members[entry.filename][1].open("xb") as dst:
                size = 0
                while chunk := src.read(256 * 1024):
                    size += len(chunk)
                    require(size <= entry.file_size, "artifact expanded beyond declared member size")
                    dst.write(chunk)
                require(size == entry.file_size, "artifact member size mismatch")


def extract(zpath, metadata, member, cap, target):
    extract_members(zpath, metadata, {member: (cap, target)})


def verify_prepared(work, revision, run, attempt, index, archive):
    work = Path(work)
    image = work / "podcairn.oci.tar"
    require(image.is_file() and not image.is_symlink()
            and hashlib.sha256(image.read_bytes()).hexdigest() == archive,
            "prepared application candidate changed")
    inspection = subprocess.run([sys.executable, "-B", "tools/inspect-oci.py", str(image), index, revision,
                                 "--origin", f"https://github.com/{REPO}"],
                                stdout=subprocess.PIPE, check=True, timeout=120)
    require(bool(inspection.stdout) and inspection.stdout == (work / "inspection.txt").read_bytes(),
            "candidate inspection evidence changed")
    subprocess.run([sys.executable, "-B", "tools/release-scan-evidence.py", "check", str(work / "scans"),
                    str(work / "inspection.txt"), revision, index, archive], check=True, timeout=120)
    # Reconstruct the verified SBOM exports and compare the actual files that
    # will be staged, not just the original CI bundle from which they came.
    sbom = runpy.run_path(str(Path(__file__).with_name("release-sbom.py")))
    with tempfile.TemporaryDirectory() as temporary:
        verified = Path(temporary) / "sboms"
        sbom["check"](work / "scans", work / "inspection.txt", verified)
        staged = work / "sboms"
        require(staged.is_dir() and not staged.is_symlink()
                and {p.name for p in staged.iterdir()} == {p.name for p in verified.iterdir()},
                "prepared SBOM inventory changed")
        for path in verified.iterdir():
            target = staged / path.name
            require(target.is_file() and not target.is_symlink() and target.stat().st_size == path.stat().st_size
                    and target.read_bytes() == path.read_bytes(), "prepared SBOM evidence changed")
        # Re-evaluate the exact native advisory dispositions against the retained
        # source package and runtime source, in addition to metadata admission.
        for arch in ("amd64", "arm64"):
            identity = sbom["identity"](work / "scans" / f"{arch}.json", work / "inspection.txt", arch)
            require((identity["run_id"], identity["run_attempt"]) == (run, attempt), "receipt attempt changed")
            sbom["native"].check_platform_record(json.loads((verified / f"{arch}-native-evidence.json").read_bytes()), identity,
                source_package=work / "sources" / f"ffmpeg-{arch}-source.tar.gz",
                runtime_source_dir=work / "sources" / "runtime")
    subprocess.run([sys.executable, "-B", "tools/release-sources.py", "verify-binding", str(work),
                    revision, run, attempt, index, archive], check=True, timeout=120)
    # Refresh the actual Go advisory data at every protected prepare/recheck;
    # changed relevant records demand a new canonical validation attempt.
    # Native source and final per-architecture dispositions were independently
    # checked above. Compare fresh authoritative records before publication.
    sbom["native"].security.refresh(sbom["native"].read_json(work / "sources/runtime/native-advisories.json"))
    subprocess.run([sys.executable, "-B", "tools/release-scan-evidence.py", "refresh-go", str(work / "scans"),
                    str(work / "inspection.txt"), revision, index, archive], check=True, timeout=360)


def main(args):
    mode, tag, revision, run, attempt, index, archive, work = args
    require(mode in ("prepare", "recheck"), "invalid operation")
    inputs(tag, revision, run, attempt, index, archive)
    context(os.environ, revision)
    release_version(tag)
    refs(tag, revision)
    validate_run(api(f"actions/runs/{run}"), revision, run, attempt)
    path = f"actions/runs/{run}/attempts/{attempt}"
    validate_jobs(paginated(path + "/jobs?per_page=100", "jobs"), revision, run, attempt, api(path), release=True)
    require(subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip() == revision,
            "checkout mismatch")
    require(not subprocess.check_output(["git", "status", "--porcelain", "--untracked-files=all"]).strip(),
            "release checkout is not clean")
    if mode == "recheck":
        verify_prepared(work, revision, run, attempt, index, archive)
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
                        "--origin", f"https://github.com/{REPO}"], stdout=f, check=True)
    subprocess.run([sys.executable, "-B", "tools/release-scan-evidence.py", "check", str(scans),
                    str(work / "inspection.txt"), revision, index, archive], check=True)
    for arch in ("amd64", "arm64"):
        receipt = json.loads((scans / f"{arch}.json").read_text())
        require((receipt["run_id"], receipt["run_attempt"]) == (run, attempt), "receipt does not match approved run attempt")
    subprocess.run([sys.executable, "-B", "tools/release-sbom.py", "check", str(scans),
                    str(work / "inspection.txt"), str(work / "sboms")], check=True)
    sources = work / "sources"
    runtime = sources / "runtime"
    runtime.mkdir(parents=True, mode=0o700)
    ffmpeg_inputs = work / "ffmpeg-inputs"
    ffmpeg_inputs.mkdir(mode=0o700)
    for a, member, cap in select_artifacts(artifacts, revision, run, attempt, sources=True):
        zpath = work / "source-artifact.zip"
        with zpath.open("xb") as f:
            subprocess.run(["gh", "api", "--hostname", "github.com", f"repos/{REPO}/actions/artifacts/{a['id']}/zip"], stdout=f, check=True, timeout=300)
        if member is None:
            (ffmpeg_inputs / "native-notices").mkdir(mode=0o700)
            members = SOURCE_ARTIFACT["destinations"](runtime, ffmpeg_inputs, SOURCE_MEMBERS)
            extract_members(zpath, a, members)
            SOURCE_ARTIFACT["verify_tree"](runtime, ffmpeg_inputs, SOURCE_MEMBERS)
        else:
            extract(zpath, a, "ffmpeg-source.tar.gz", cap, sources / member)
        zpath.unlink()
    handoff = runpy.run_path(str(Path(__file__).with_name("decoder") / "native-handoff.py"))
    for arch in ("amd64", "arm64"):
        evidence = json.loads((work / "sboms" / f"{arch}-native-evidence.json").read_text())
        _, package_files = handoff["check_source"](sources / f"ffmpeg-{arch}-source.tar.gz",
                                                    evidence["producer"]["decoder_sha256"], arch,
                                                    include_contents=True)
        for name in ("ffmpeg-9.1.tar.xz", "ffmpeg-9.1.tar.xz.asc", "ffmpeg-devel.asc"):
            require(package_files[name] == (ffmpeg_inputs / name).read_bytes(),
                    "native build source differs from advisory-reviewed source artifact")
    subprocess.run([sys.executable, "-B", "tools/release-sources.py", "bind", str(work),
                    revision, run, attempt, index, archive], check=True, timeout=120)
    verify_prepared(work, revision, run, attempt, index, archive)
    print("Exact native application candidate, source, scan receipts and SBOMs verified")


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
