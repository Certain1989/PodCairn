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
import resource
import subprocess
import sys
import zipfile
import stat
import runpy
import tempfile
import time

REPO = "Certain1989/PodCairn"
REPO_ID = 1476064868
WORKFLOW = ".github/workflows/validate.yaml"
RACE = runpy.run_path(str(Path(__file__).with_name("race-shard.py")))
RACE_SHARDS = RACE["phase_shards"]
# Decoder-independent shards start early; the rest wait for the native decoder.
RACE_EARLY_JOBS = {f"race-early ({i})" for i in RACE_SHARDS("independent")}
RACE_DECODER_JOBS = {f"race ({i})" for i in RACE_SHARDS("decoder")}
RACE_JOBS = RACE_EARLY_JOBS | RACE_DECODER_JOBS
PLATFORMS = {f"({runner}, {arch})" for runner, arch in
             (("ubuntu-26.04", "amd64"), ("ubuntu-26.04-arm", "arm64"))}
NATIVE_JOBS = {f"qualification {platform}" for platform in PLATFORMS}
SOURCE_DECODER_JOBS = {f"source-decoder ({part})" for part in range(RACE["DECODER_PARTS"])}
CORE_JOBS = {"classify", "source-check", "browser-forms", "source-security", "check", "candidate", "deep", "race-compile", "native-admission",
             *SOURCE_DECODER_JOBS, *RACE_JOBS, "filesystem (ext4)", "filesystem (xfs)", "filesystem (btrfs)", "filesystem (zfs)",
             *(f"image-smoke {platform}" for platform in PLATFORMS)}
WEEKLY_JOB = "weekly-security"
JOBS = CORE_JOBS | NATIVE_JOBS | {WEEKLY_JOB}
SKIPPED_MATRIX_FAMILIES = {
    "source-decoder": SOURCE_DECODER_JOBS,
    "race-early": RACE_EARLY_JOBS,
    "race": RACE_DECODER_JOBS,
    "filesystem": {"filesystem (ext4)", "filesystem (xfs)", "filesystem (btrfs)", "filesystem (zfs)"},
    "image-smoke": {f"image-smoke {platform}" for platform in PLATFORMS},
}
LIMIT = 128 * 1024 * 1024
# Semantic version, optionally an alpha, beta or release-candidate pre-release
# (published as a GitHub pre-release, never as the latest release).
VERSION_PATTERN = r"(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)(?:-(?:alpha|beta|rc)\.[1-9][0-9]{0,3})?"
SOURCE_ARTIFACT = runpy.run_path(str(Path(__file__).with_name("decoder") / "source-artifact.py"))
SOURCE_MEMBERS = SOURCE_ARTIFACT["specification"]()
SOURCE_ARTIFACT_LIMIT = sum(cap for cap, _ in SOURCE_MEMBERS.values())


class PreflightError(ValueError):
    pass


def require(condition, message):
    if not condition:
        raise PreflightError(message)


def inputs(tag, revision, run, attempt, index, archive):
    for value, pattern in ((tag, "v" + VERSION_PATTERN),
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


def repeated(read, pause=5):
    """Repeat a read-only request that failed or stalled, at most twice.

    Only the transfer is repeated. Callers check the content afterwards, and a
    wrong answer is never asked for again.
    """
    for attempt in range(3):
        try:
            return read(attempt)
        except subprocess.SubprocessError:
            if attempt == 2:
                raise
            time.sleep(pause)


def read_api(args, timeout):
    return json.loads(repeated(lambda _: subprocess.check_output(
        ["gh", "api", "--hostname", "github.com", *args], timeout=timeout)))


def api(path, repo=REPO):
    # gh handles authenticated API redirects; no signed download URL is logged.
    return read_api([f"repos/{repo}/{path}"], timeout=30)


def paginated(path, field, repo=REPO):
    # The API's total_count describes the full collection, not the current page.
    pages = read_api(["--paginate", "--slurp", f"repos/{repo}/{path}"], timeout=60)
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
    require(jobs[WEEKLY_JOB]["status"] == "completed" and jobs[WEEKLY_JOB]["conclusion"] == "skipped",
            "full release run has unexpected weekly qualification")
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
    require(jobs[WEEKLY_JOB]["status"] == "completed" and jobs[WEEKLY_JOB]["conclusion"] == "skipped",
            "full validation has unexpected weekly qualification")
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
    successful = {"classify-security", "source-security", WEEKLY_JOB}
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
                 **{f"native-ffmpeg-source-{arch}-{revision}-{attempt}": (f"ffmpeg-{arch}-source.tar.gz", 256 * 1024 * 1024)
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


def download_artifact(metadata, path):
    cap = metadata['size_in_bytes']
    def bounds():
        resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
        resource.setrlimit(resource.RLIMIT_FSIZE, (cap, cap))
    route = f"repos/{REPO}/actions/artifacts/{metadata['id']}/zip"
    with path.open('xb') as out, tempfile.TemporaryFile() as err:
        def read(attempt):
            out.seek(0)
            out.truncate()
            # A stalled transfer gives way early; the last one may take longer.
            subprocess.run(['gh', 'api', '--hostname', 'github.com', route], stdin=subprocess.DEVNULL,
                           stdout=out, stderr=err, check=True, timeout=(120, 120, 300)[attempt], preexec_fn=bounds)
        repeated(read)


def exact_artifact(items, revision, run, name, cap, target, inventory):
    matches = [item for item in items if item['name'] == name]
    require(len(matches) == 1, 'missing or ambiguous exact maintenance artifact')
    item = matches[0]
    origin = item['workflow_run']
    require(origin.get('id') == int(run) and origin.get('head_sha') == revision
            and origin.get('repository_id') == origin.get('head_repository_id') == REPO_ID
            and origin.get('head_branch') == 'main' and item.get('expired') is False
            and type(item.get('id')) is int and item['id'] > 0
            and type(item.get('size_in_bytes')) is int and 0 < item['size_in_bytes'] <= cap + 65536
            and re.fullmatch(r'sha256:[a-f0-9]{64}', item.get('digest', '')), 'invalid exact maintenance artifact')
    download_artifact(item, target)
    extract_members(target, item, inventory)
    target.unlink()


def stage_candidate(work, artifacts, revision, run, attempt):
    scans = work/'scans'
    scans.mkdir(mode=0o700)
    for item, member, cap in select_artifacts(artifacts, revision, run, attempt):
        archive = work/'qualified-artifact.zip'
        download_artifact(item, archive)
        extract(archive, item, member, cap, (work if member.endswith('.tar') else scans)/member)
        archive.unlink()


def stage_sources(work, artifacts, revision, run, attempt):
    sources = work/'sources'
    runtime = sources/'runtime'
    runtime.mkdir(parents=True, mode=0o700)
    inputs = work/'ffmpeg-inputs'
    inputs.mkdir(parents=True, mode=0o700)
    for item, member, cap in select_artifacts(artifacts, revision, run, attempt, sources=True):
        archive = work/'qualified-source.zip'
        download_artifact(item, archive)
        if member is None:
            entries = SOURCE_ARTIFACT['destinations'](runtime, inputs, SOURCE_MEMBERS)
            extract_members(archive, item, entries)
            SOURCE_ARTIFACT['verify_tree'](runtime, inputs, SOURCE_MEMBERS)
        else:
            extract(archive, item, 'ffmpeg-source.tar.gz', cap, sources/member)
        archive.unlink()


def check_fixed_source(work, evidence, arch, revision, run, attempt, *, compare_ffmpeg_inputs=False,
                       current_tracker=None, qualified_at=None):
    """Repeat direct native source and generated advisory evidence verification."""
    tools = Path(__file__).parent
    proof = runpy.run_path(str(tools/'debian-proof.py'))
    ffmpeg = runpy.run_path(str(tools/'decoder/native-evidence.py'))
    expected = {'config_components.h': 1024*1024, 'ffmpeg-link.map': 16*1024*1024,
                'debian/linked-inputs.tsv': 1024*1024, 'debian/package-closure.json': 4*1024*1024}
    inputs = tuple(proof['VERIFY']['SOURCE'])
    if compare_ffmpeg_inputs:
        expected.update({name: proof['VERIFY']['MAX_FILE'] for name in inputs})
    sources = work/'sources'
    checked, _ = proof['verify_detached_source'](sources/f'ffmpeg-{arch}-source.tar.gz',
                    evidence['decoder_sha256'][7:], arch, evidence['source_sha256'][7:], selected=expected)
    runtime = sources/'runtime'
    source_record = ffmpeg['check_source'](runtime, revision, run, attempt, require_fresh=qualified_at is None)
    require(source_record == evidence['ffmpeg_advisory_record'], 'candidate FFmpeg advisory evidence changed')
    dispositions = ffmpeg['final_advisories'](
        ffmpeg['read_json'](runtime/'native-advisories.json'), arch, expected, source_record,
        {'decoder_sha256': evidence['decoder_sha256'][7:], 'source_sha256': checked},
        require_fresh=qualified_at is None)
    require(dispositions == evidence['ffmpeg'] and not dispositions['unresolved'],
            'FFmpeg build advisory disposition differs from exact source')
    if compare_ffmpeg_inputs:
        for name in inputs:
            require(expected[name] == (work/'ffmpeg-inputs'/name).read_bytes(),
                    'native build source differs from advisory-reviewed source artifact')
    if current_tracker is not None:
        security = runpy.run_path(str(tools/'debian-security.py'))
        tracker, record = current_tracker
        result = security['assess'](expected['debian/package-closure.json'], tracker, record, arch, 'native',
                                    expected['debian/linked-inputs.tsv'].decode('ascii'))
        require('sha256:'+security['canonical_digest'](result['components']) == evidence['debian_advisory_scope'],
                'linked Debian advisory scope changed; require fresh native qualification')
        old = evidence['debian_linked']['tracker']
        retrieved = datetime.fromisoformat(old['retrieved'])
        require(retrieved.tzinfo is not None and timedelta(0) <= (qualified_at or datetime.now(retrieved.tzinfo))
                - retrieved <= timedelta(days=7), 'linked Debian advisory disposition is stale')


def refresh_build_runtime(work, revision, run, attempt):
    advisory = runpy.run_path(str(Path(__file__).with_name('native-role-advisories.py')))
    record = work/'build-runtime-advisories.json'
    require(record.is_file() and not record.is_symlink() and 0 < record.stat().st_size <= 1024*1024,
            'missing qualified build runtime advisory observations')
    old = json.loads(record.read_bytes())
    require((old['revision'], old['run_id'], old['run_attempt']) == (revision, run, attempt)
            and old['vendors'].keys() == set(advisory['REPOS']), 'mixed build runtime advisory context')
    retrieved = datetime.fromisoformat(old['retrieved'])
    require(retrieved.tzinfo is not None and timedelta(0) <= datetime.now(retrieved.tzinfo) - retrieved <= timedelta(days=7),
            'stale build runtime advisory observations')
    with tempfile.TemporaryDirectory(prefix='podcairn-release-runtime-') as staged:
        target = Path(staged)/'current.json'
        advisory['collect'](revision, run, attempt, target)
        fresh = json.loads(target.read_bytes())
        require(old['vendors'] == fresh['vendors'], 'build runtime advisory content changed; require fresh native qualification')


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
        # Re-evaluate native package and linked-disposition evidence without
        # executing an executable or reconstructing a runtime image.
        evidence = {arch: json.loads((verified / f"{arch}-native-evidence.json").read_bytes())
                    for arch in ("amd64", "arm64")}
        with tempfile.TemporaryDirectory(prefix='podcairn-release-advisories-') as fresh:
            security = runpy.run_path(str(Path(__file__).with_name('debian-security.py')))
            destination = Path(fresh)/'tracker'
            security['fetch'](destination)
            tracker = security['load_tracker'](destination)
            refresh_build_runtime(work, revision, run, attempt)
            for arch, native in evidence.items():
                identity = sbom["identity"](work / "scans" / f"{arch}.json", work / "inspection.txt", arch)
                require((identity["run_id"], identity["run_attempt"]) == (run, attempt), "receipt attempt changed")
                check_fixed_source(work, native, arch, revision, run, attempt, current_tracker=tracker)
    subprocess.run([sys.executable, "-B", "tools/release-sources.py", "verify-binding", str(work),
                    revision, run, attempt, index, archive], check=True, timeout=120)
    # Refresh the actual Go advisory data at every protected prepare/recheck;
    # changed relevant records demand a new canonical validation attempt.
    # Native source and final per-architecture dispositions were independently
    # checked above. Compare fresh authoritative records before publication.
    native = runpy.run_path(str(Path(__file__).with_name("decoder") / "native-evidence.py"))
    native["security"].refresh(native["read_json"](work / "sources/runtime/native-advisories.json"))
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
    scans = work/'scans'
    artifacts = paginated(f"actions/runs/{run}/artifacts?per_page=100", "artifacts")
    stage_candidate(work, artifacts, revision, run, attempt)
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
    stage_sources(work, artifacts, revision, run, attempt)
    exact_artifact(artifacts['artifacts'], revision, run, f'build-runtime-advisories-{revision}-{attempt}',
                   1024*1024, work/'build-role.zip',
                   {'build-runtime-advisories.json': (1024*1024, work/'build-runtime-advisories.json')})
    for arch in ("amd64", "arm64"):
        evidence = json.loads((work / "sboms" / f"{arch}-native-evidence.json").read_text())
        check_fixed_source(work, evidence, arch, revision, run, attempt, compare_ffmpeg_inputs=True)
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
