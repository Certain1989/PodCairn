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
import runpy
import shutil
import tempfile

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
IDENTITY_REVISION_FILES_LIMIT = 64 * 1024 * 1024
SOURCE_ROOT = Path(__file__).resolve().parents[1]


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


def job_inventory(payload, revision, run, attempt, *, weekly=False):
    jobs = payload["jobs"]
    require(payload["total_count"] == len(jobs) and len(jobs) <= 100, "incomplete job inventory")
    require(all(j.get("run_id") == int(run) and j.get("run_attempt") == int(attempt)
                and j.get("head_sha") == revision and type(j.get("id")) is int
                and j["id"] > 0 for j in jobs), "job origin does not match approved run attempt")
    require(len({j["id"] for j in jobs}) == len(jobs), "duplicate job identity")
    names = [j["name"] for j in jobs]
    actual = set(names) - {"maintenance-incident"}
    accepted = (ALL_JOBS, CORE_JOBS | NATIVE_JOBS | {"application-qualification"},
                CORE_JOBS | APPLICATION_JOBS | {"qualification"})
    if weekly:
        weekly_groups = set()
        renamed = (CORE_JOBS - {"classify"}) | {"classify-security"}
        for native_family in (NATIVE_JOBS, {"qualification"}):
            for app_family in (APPLICATION_JOBS, {"application-qualification"}):
                for race in (RACE_JOBS, {"race"}):
                    for filesystem in ({"filesystem (ext4)", "filesystem (xfs)"}, {"filesystem"}):
                        weekly_groups.add(frozenset((renamed - RACE_JOBS - {"filesystem (ext4)", "filesystem (xfs)"})
                                                    | native_family | app_family | race | filesystem))
        accepted = tuple(weekly_groups)
    require(len(names) == len(set(names)) and actual in accepted,
        "missing or duplicate qualification job; use a fresh complete Validate dispatch")
    race_names = {name for name in names if name.startswith("race (")}
    require(race_names == RACE_JOBS or weekly and "race" in names and not race_names,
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


def validate_component_producer(record, payload, revision, run, attempt):
    """Validate the native producer route independently from application release evidence."""
    if record.get("event") == "pull_request":
        require(record.get("id") == int(run) and record.get("run_attempt") == int(attempt)
                and record.get("head_sha") == revision
                and record.get("repository", {}).get("id") == REPO_ID
                and record.get("head_repository", {}).get("id") == REPO_ID
                and record.get("path") == WORKFLOW
                and isinstance(record.get("head_branch"), str)
                and 0 < len(record["head_branch"]) <= 255
                and record.get("status") == "completed" and record.get("conclusion") == "success",
                "unqualified component pull request producer run")
    else:
        validate_run(record, revision, run, attempt)

    jobs = job_inventory(payload, revision, run, attempt)
    required = qualification_job_set(jobs)
    require(required == CORE_JOBS | NATIVE_JOBS,
            "component producer must complete the native construction family")
    if record.get("event") == "pull_request":
        require(jobs["deep"].get("status") == "completed" and jobs["deep"].get("conclusion") == "skipped",
                "component pull request producer must skip deep application qualification")
        required = required - {"deep"}
    fresh_successes(jobs, required, timestamp(record.get("run_started_at")), timestamp(record.get("updated_at")))
    return jobs


def component_identity_at_revision(revision, *, source=SOURCE_ROOT, recipe_files=None,
                                   qualification_files=None, media_directory="pkg/podcairn/testdata/media",
                                   episode_path=None):
    """Read exact recipe/policy bytes from a trusted Git revision, including older main heads."""
    require(re.fullmatch(r"[a-f0-9]{40}", revision or "") is not None,
            "invalid component identity source revision")
    if recipe_files is None or qualification_files is None:
        component = runpy.run_path(str(Path(__file__).with_name("decoder") / "component.py"))
        recipe_files = component["RECIPE_FILES"]
        qualification_files = component["QUALIFICATION_FILES"]
    recipe_paths = set(recipe_files)
    policy_paths = set(qualification_files)
    if episode_path is not None:
        policy_paths.add(episode_path)
    component_module = runpy.run_path(str(Path(__file__).with_name("decoder") / "component.py"))
    workflow_path = component_module["WORKFLOW_PATH"]
    workflow_identity_path = component_module["WORKFLOW_IDENTITY_PATH"]
    pathspecs = sorted(recipe_paths | policy_paths | {media_directory, workflow_path})

    def git(*args, **kwargs):
        return subprocess.check_output(["git", *args], cwd=source, timeout=60, **kwargs)

    if subprocess.run(["git", "cat-file", "-e", f"{revision}^{{commit}}"], cwd=source,
                      stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=30).returncode:
        # Workflow checkouts are shallow. Fetch only the exact trusted run head
        # needed for identity comparison; do not broaden the checkout history.
        origin = git("remote", "get-url", "origin", text=True).strip().removesuffix(".git")
        require(origin == f"https://github.com/{REPO}",
                "cannot establish component identity from a noncanonical source remote")
        subprocess.run(["git", "fetch", "--no-tags", "--depth=1", "origin", revision],
                       cwd=source, check=True, stdout=subprocess.DEVNULL, timeout=120)
    tree = git("ls-tree", "-r", "-z", revision, "--", *pathspecs)
    blob_ids = {}
    media_prefix = media_directory.rstrip("/") + "/"
    for row in tree.split(b"\0"):
        if not row:
            continue
        metadata, raw_path = row.split(b"\t", 1)
        mode, kind, oid = metadata.split()
        path = raw_path.decode("utf-8", "strict")
        require(path in recipe_paths or path in policy_paths or path == workflow_path
                or path.startswith(media_prefix),
                "unexpected path in component identity source")
        require(mode in (b"100644", b"100755") and kind == b"blob",
                "component identity source contains a nonregular input")
        blob_ids[path] = oid.decode("ascii")
    requested = sorted(set(blob_ids.values()))
    raw = git("cat-file", "--batch", input=b"".join(oid.encode("ascii") + b"\n" for oid in requested))
    require(len(raw) <= IDENTITY_REVISION_FILES_LIMIT,
            "component identity source exceeds the bounded input size")
    digests_by_oid = {}
    content_by_oid = {}
    offset = 0
    for oid in requested:
        end_header = raw.find(b"\n", offset)
        require(end_header >= 0, "truncated component identity blob header")
        fields = raw[offset:end_header].split()
        require(len(fields) == 3 and fields[0].decode("ascii") == oid and fields[1] == b"blob",
                "component identity blob lookup failed")
        size = int(fields[2])
        require(0 <= size <= IDENTITY_REVISION_FILES_LIMIT,
                "component identity file exceeds the bounded input size")
        start, end = end_header + 1, end_header + 1 + size
        require(end < len(raw) and raw[end:end + 1] == b"\n", "truncated component identity blob")
        content = raw[start:end]
        digests_by_oid[oid] = hashlib.sha256(content).hexdigest()
        content_by_oid[oid] = content
        offset = end + 1
    recipe = {path: digests_by_oid[blob_ids[path]] if path in blob_ids else None
              for path in sorted(recipe_paths)}
    qualification = {path: digests_by_oid[blob_ids[path]] if path in blob_ids else None
                     for path in sorted(policy_paths | {path for path in blob_ids
                                                        if path.startswith(media_prefix) and path != workflow_path})}
    if workflow_path in blob_ids:
        projection = component_module["native_workflow_projection"](content_by_oid[blob_ids[workflow_path]])
        qualification[workflow_identity_path] = hashlib.sha256(projection).hexdigest()
    else:
        qualification[workflow_identity_path] = None
    component = component_module
    digests = component["identity_digests"](recipe=recipe, qualification=qualification)
    return digests["recipe_sha256"], digests["qualification_policy_sha256"]


def verify_reconstruction_artifacts(record, proof_context):
    """Prove a later reconstruction matches the admitted bytes and current source evidence."""
    revision = record["head_sha"]
    run, attempt = str(record["id"]), str(record["run_attempt"])
    started = timestamp(record.get("run_started_at"))
    now = datetime.now().astimezone()
    require(timedelta(0) <= now - started <= timedelta(days=31),
            "latest matching reconstruction is stale")
    artifacts = paginated(f"actions/runs/{run}/artifacts?per_page=100", "artifacts")
    require(artifacts["total_count"] == len(artifacts["artifacts"]), "incomplete reconstruction artifact inventory")
    expected_names = {f"native-source-{revision}-{attempt}",
                      *(f"native-oci-{arch}-{revision}-{attempt}" for arch in ("amd64", "arm64"))}
    require(len({a.get("name") for a in artifacts["artifacts"]}) == len(artifacts["artifacts"]),
            "duplicate reconstruction artifact names")
    selected = {}
    for name in expected_names:
        rows = [a for a in artifacts["artifacts"] if a.get("name") == name]
        require(len(rows) == 1, "missing reconstruction proof artifact")
        item = rows[0]
        origin = item.get("workflow_run")
        require(type(item.get("id")) is int and item["id"] > 0 and not item.get("expired")
                and type(item.get("size_in_bytes")) is int and 0 < item["size_in_bytes"] <= 130 * 1024 * 1024
                and re.fullmatch(r"sha256:[a-f0-9]{64}", item.get("digest", ""))
                and type(origin) is dict and origin.get("id") == int(run)
                and origin.get("repository_id") == REPO_ID and origin.get("head_repository_id") == REPO_ID
                and origin.get("head_branch") == "main" and origin.get("head_sha") == revision,
                "invalid reconstruction proof artifact origin or metadata")
        selected[name] = item

    with tempfile.TemporaryDirectory(prefix="podcairn-reconstruction-") as temp:
        root = Path(temp)
        source_dir = root / "source"
        source_dir.mkdir()
        native_module = runpy.run_path(str(Path(__file__).with_name("decoder") / "native-evidence.py"))
        source_item = selected[f"native-source-{revision}-{attempt}"]
        zpath = root / "source.zip"
        with zpath.open("xb") as output:
            subprocess.run(["gh", "api", "--hostname", "github.com",
                            f"repos/{REPO}/actions/artifacts/{source_item['id']}/zip"],
                           stdout=output, check=True, timeout=300)
        extract_members(zpath, source_item, {name: (size, source_dir / name)
                                             for name, size in SOURCE_MEMBERS.items()})
        source_record = native_module["check_source"](source_dir, revision, run, attempt, require_fresh=True)
        source_tools = runpy.run_path(str(Path(__file__).with_name("release-sources.py")))
        require(source_tools["relevant_advisory_identity"](native_module["read_json"](source_dir / "native-advisories.json"))
                == source_tools["relevant_advisory_identity"](proof_context["current_advisories"]),
                "reconstruction advisory findings differ from current source evidence")

        component = runpy.run_path(str(Path(__file__).with_name("decoder") / "component.py"))
        consumer = runpy.run_path(str(Path(__file__).with_name("decoder") / "component-consumer.py"))
        handoff = runpy.run_path(str(Path(__file__).with_name("decoder") / "native-handoff.py"))
        verified = {}
        for arch in ("amd64", "arm64"):
            artifact = selected[f"native-oci-{arch}-{revision}-{attempt}"]
            arch_dir = root / arch
            arch_dir.mkdir()
            zpath = root / (arch + ".zip")
            with zpath.open("xb") as output:
                subprocess.run(["gh", "api", "--hostname", "github.com",
                                f"repos/{REPO}/actions/artifacts/{artifact['id']}/zip"],
                               stdout=output, check=True, timeout=300)
            extract_members(zpath, artifact, {name: (cap, arch_dir / name) for name, cap in (
                ("native.json", 4096), ("platform.oci.tar", 64 * 1024 * 1024),
                ("ffmpeg-source.tar.gz", 32 * 1024 * 1024))})
            evidence = native_module["platform_identity"](
                arch_dir, source_record, arch, revision, run, attempt,
                f"https://github.com/{REPO}", source_dir=source_dir)
            admitted = proof_context["packages"][arch]
            manifest = component["verify_package"](admitted, arch, require_fresh=False)
            pin = consumer["pin_for"](consumer["DEFAULT_LOCK"], arch)
            producer = evidence["producer"]
            require(producer["decoder_sha256"] == manifest["executable"]["sha256"]
                    and producer["builder_fingerprint"] == manifest["qualification"]["builder_fingerprint"],
                    "reconstruction differs from admitted component; changed decoder requires "
                    "separately qualified owner-controlled admission")
            require(source_record["runtime_source_sha256"] == manifest["qualification"]["runtime_source_sha256"],
                    "reconstruction runtime source differs from admitted component")
            _, new_members = handoff["check_source"](arch_dir / "ffmpeg-source.tar.gz",
                                                       producer["decoder_sha256"], arch, include_members=True)
            _, old_members = handoff["check_source"](admitted / "ffmpeg-source.tar.gz",
                                                       manifest["executable"]["sha256"], arch, include_members=True)
            recipe = set(runpy.run_path(str(Path(__file__).with_name("decoder") / "verify-artifacts.py"))["SOURCE"])
            recipe |= {"LICENSE", "config.h", "config_components.h", "configure-summary",
                       "installed-apks", "native-inputs", "ffmpeg-link.map"}
            recipe |= {"tools/decoder/" + name for name in runpy.run_path(
                str(Path(__file__).with_name("decoder") / "verify-artifacts.py"))["RECIPE"]}
            recipe |= set(runpy.run_path(str(Path(__file__).with_name("decoder") / "verify-artifacts.py"))["BUILDER_RECIPE"])
            require(all(new_members.get(name) == old_members.get(name) for name in recipe),
                    "reconstruction source material differs from admitted component")
            require(component["identity_digests"](manifest["recipe"], manifest["qualification_policy"])
                    == {key: pin[key] for key in ("recipe_sha256", "qualification_policy_sha256")},
                    "admitted package recipe/policy changed during reconstruction proof")
            verified[arch] = {"decoder_sha256": producer["decoder_sha256"],
                              "source_members": {name: new_members[name] for name in sorted(recipe)}}
        proof = {"revision": revision, "run": run, "attempt": attempt,
                 "recipe_sha256": proof_context["identity"][0],
                 "qualification_policy_sha256": proof_context["identity"][1],
                 "runtime_source_sha256": source_record["runtime_source_sha256"],
                 "advisories_sha256": source_record["advisories_sha256"], "platforms": verified}
        proof_context["verified"] = proof
        return proof


def require_latest_component_reconstruction(admitted_identity, component_qualification,
                                           get_runs=paginated, get_jobs=paginated, get_run=api,
                                           identity_at=component_identity_at_revision, *, proof_context=None):
    """Check only monthly refreshes applicable to the exact admitted recipe/policy identity.

    The admitted packages supply the initial successful reconstruction. Later
    monthly attempts are compared by their actual source-tree inputs, so app
    commits and squash commits retain applicability while genuinely changed
    component inputs do not inherit old failures.
    """
    require(type(admitted_identity) is tuple and len(admitted_identity) == 2
            and all(type(value) is str and re.fullmatch(r"[a-f0-9]{64}", value)
                    for value in admitted_identity),
            "invalid admitted component recipe/policy identity")
    require(type(component_qualification) is dict
            and set(component_qualification) == {"amd64", "arm64"},
            "incomplete admitted component producer inventory")
    producer_positions = []
    identity_cache = {}

    def identity_for(revision):
        if revision not in identity_cache:
            identity_cache[revision] = identity_at(revision)
        return identity_cache[revision]

    for arch, producer in sorted(component_qualification.items()):
        require(type(producer) is dict and
                all(type(producer.get(key)) is str for key in ("revision", "run", "attempt"))
                and re.fullmatch(r"[a-f0-9]{40}", producer["revision"])
                and re.fullmatch(r"[1-9][0-9]{0,19}", producer["run"])
                and re.fullmatch(r"[1-9][0-9]{0,8}", producer["attempt"]),
                "invalid admitted component producer provenance")
        require(identity_for(producer["revision"]) == admitted_identity,
                "admitted package producer revision does not match its recipe/policy pins")
        record = get_run(f"actions/runs/{producer['run']}/attempts/{producer['attempt']}")
        require(type(record.get("id")) is int and record["id"] == int(producer["run"])
                and type(record.get("run_attempt")) is int and record["run_attempt"] > 0
                and record.get("run_attempt") == int(producer["attempt"])
                and record.get("head_sha") == producer["revision"]
                and record.get("path") == WORKFLOW
                and record.get("repository", {}).get("id") == REPO_ID
                and record.get("head_repository", {}).get("id") == REPO_ID
                and record.get("event") in ("push", "pull_request", "schedule", "workflow_dispatch")
                and record.get("status") == "completed" and record.get("conclusion") == "success"
                and type(record.get("run_number")) is int and record["run_number"] > 0,
                "admitted component producer attempt is not a trusted successful run")
        if record.get("event") == "workflow_dispatch":
            require(record.get("actor", {}).get("login") == "Certain1989"
                    and record.get("triggering_actor", {}).get("login") == "Certain1989",
                    "component producer dispatch was not owner initiated")
        producer_jobs_payload = get_jobs(
            f"actions/runs/{producer['run']}/attempts/{producer['attempt']}/jobs?per_page=100", "jobs")
        producer_jobs = validate_component_producer(record, producer_jobs_payload,
                                                    producer["revision"], producer["run"], producer["attempt"])
        require(all(producer_jobs[name].get("conclusion") == "success" for name in NATIVE_JOBS),
                "admitted component producer attempt did not qualify both native architectures")
        producer_positions.append((record["run_number"], record["run_attempt"]))
    boundary = max(producer_positions)

    scheduled = get_runs("actions/workflows/validate.yaml/runs?event=schedule&per_page=100", "workflow_runs")
    dispatched = get_runs("actions/workflows/validate.yaml/runs?event=workflow_dispatch&per_page=100", "workflow_runs")
    reconstructions = [
        (record, "schedule")
        for record in scheduled["workflow_runs"]
        if record.get("display_title") == "Validate monthly component reconstruction"
    ] + [
        (record, "workflow_dispatch")
        for record in dispatched["workflow_runs"]
        if record.get("display_title") == "Validate owner requested component reconstruction"
    ]
    reconstructions.sort(key=lambda item: (item[0].get("run_number", 0), item[0].get("run_attempt", 0)), reverse=True)
    for record, event in reconstructions:
        number, attempt = record.get("run_number"), record.get("run_attempt")
        require(type(number) is int and number > 0 and type(attempt) is int and attempt > 0,
                "monthly reconstruction has unresolved run ordering")
        if (number, attempt) < boundary:
            continue  # Superseded by the admitted package's later verified producer.
        require(record.get("path") == WORKFLOW and record.get("event") == event
                and record.get("head_branch") == "main"
                and record.get("repository", {}).get("id") == REPO_ID
                and record.get("head_repository", {}).get("id") == REPO_ID
                and re.fullmatch(r"[a-f0-9]{40}", record.get("head_sha", ""))
                and type(record.get("id")) is int and record["id"] > 0,
                "component reconstruction has an unexpected or unresolved origin")
        if event == "workflow_dispatch":
            require(record.get("actor", {}).get("login") == "Certain1989"
                    and record.get("triggering_actor", {}).get("login") == "Certain1989",
                    "component reconstruction dispatch was not owner initiated")
        revision = record["head_sha"]
        if identity_for(revision) != admitted_identity:
            continue
        run, attempt_text = str(record["id"]), str(attempt)
        payload = get_jobs(f"actions/runs/{run}/attempts/{attempt_text}/jobs?per_page=100", "jobs")
        validate_jobs(payload, revision, run, attempt_text, record)
        jobs = {job["name"]: job for job in payload["jobs"]}
        require(all(jobs[name].get("conclusion") == "success" for name in NATIVE_JOBS),
                "latest applicable component reconstruction did not qualify both native architectures")
        if proof_context is not None:
            proof_context["identity"] = admitted_identity
            verify_reconstruction_artifacts(record, proof_context)
        return record
    # No later matching monthly attempt: fresh, exact package receipts already
    # verified by bind-admitted-release remain the current reconstruction.
    return None


def require_prepared_component_reconstruction(work, revision, run, attempt, index, archive,
                                              *, latest=require_latest_component_reconstruction):
    """Revalidate admitted component identity and freshness on protected recheck."""
    work = Path(work)
    binding_path = work / "sources/native-source-binding.json"
    require(binding_path.is_file() and not binding_path.is_symlink(),
            "prepared release component binding is missing")
    binding = json.loads(binding_path.read_text(encoding="utf-8"))
    require(type(binding) is dict and
            all(binding.get(key) == value for key, value in
                (("revision", revision), ("run", run), ("attempt", attempt),
                 ("index", index), ("archive_sha256", archive))),
            "prepared release component binding does not match the candidate")
    route = runpy.run_path(str(Path(__file__).with_name("decoder") / "qualification-route.py"))
    component = runpy.run_path(str(Path(__file__).with_name("decoder") / "component.py"))
    consumer = runpy.run_path(str(Path(__file__).with_name("decoder") / "component-consumer.py"))
    source_tools = runpy.run_path(str(Path(__file__).with_name("release-sources.py")))
    lock = route["LOCK"]
    lock_data = json.loads(lock.read_text(encoding="utf-8"))
    identities = {(pin["recipe_sha256"], pin["qualification_policy_sha256"])
                  for pin in lock_data["components"].values()}
    require(len(identities) == 1, "admitted platform pins do not share one component recipe/policy identity")
    admitted_identity = next(iter(identities))
    qualification = {}
    advisory_stamps = []
    for arch in ("amd64", "arm64"):
        package = work / "components" / arch
        manifest = component["verify_package"](package, arch, require_fresh=False)
        pin = consumer["pin_for"](lock, arch)
        manifest_raw = (package / "component.json").read_bytes()
        require(hashlib.sha256(manifest_raw).hexdigest() == pin["manifest_sha256"]
                and component["identity_digests"](manifest["recipe"], manifest["qualification_policy"])
                == {key: pin[key] for key in ("recipe_sha256", "qualification_policy_sha256")},
                "prepared component differs from its admitted recipe/policy pin")
        producer = json.loads((package / "qualification/native.json").read_text(encoding="utf-8"))
        qualification[arch] = {key: producer[key] for key in
                               ("revision", "run", "attempt", "builder_fingerprint", "index")}
        require(binding.get("component_qualification", {}).get(arch) == qualification[arch],
                "prepared component producer differs from its release binding")
        advisories = json.loads((package / "corresponding-source/runtime/native-advisories.json").read_text(encoding="utf-8"))
        advisory_stamps.append(advisories.get("retrieved"))
    require(binding.get("component_qualification") == qualification,
            "prepared release component producer inventory is incomplete")
    current_advisories = json.loads((work / "sources/runtime/native-advisories.json").read_text(encoding="utf-8"))
    proof_context = {"packages": {arch: work / "components" / arch for arch in ("amd64", "arm64")},
                     "current_advisories": current_advisories, "identity": admitted_identity}
    result = latest(admitted_identity, qualification, proof_context=proof_context)
    if proof_context.get("verified") is None:
        for stamp in advisory_stamps:
            source_tools["require_current_reconstruction"](stamp)
    return result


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


def validate_weekly_active_attempt(record, payload, revision, run, attempt, repo_id):
    require(record.get("id") == int(run) and record.get("run_attempt") == int(attempt)
            and record.get("head_sha") == revision and record.get("repository", {}).get("id") == repo_id
            and record.get("path") == WORKFLOW and record.get("event") == "schedule"
            and record.get("status") == "in_progress", "weekly security attempt origin mismatch")
    jobs = job_inventory(payload, revision, run, attempt, weekly=True)
    check = jobs["check"]
    require(check.get("status") == "in_progress" and check.get("conclusion") is None,
            "weekly aggregate job is not executing in this attempt")
    successful = {"classify-security", "source-security", "candidate",
                  *(f"image-smoke {platform}" for platform in PLATFORMS)}
    skipped = (CORE_JOBS - {"classify", "check", "source-security", "candidate", "deep", "race",
                            *RACE_JOBS, "filesystem (ext4)", "filesystem (xfs)",
                            *(f"image-smoke {platform}" for platform in PLATFORMS)})
    # Weekly qualification selects exactly one construction family. Both the
    # pre-admission/native route and the admitted/application route run the
    # two architecture producers; only the non-selected family is skipped.
    family_members = (("qualification", NATIVE_JOBS),
                      ("application-qualification", APPLICATION_JOBS))
    selected = []
    for marker, members in family_members:
        names = members if marker not in jobs else {marker}
        states = {(jobs[name].get("status"), jobs[name].get("conclusion")) for name in names}
        if states == {("completed", "success")}:
            selected.append((marker, names, members))
        elif states != {("completed", "skipped")}:
            raise PreflightError("weekly construction family is incomplete: " + marker)
    require(len(selected) == 1, "weekly attempt must complete exactly one construction family")
    selected_marker, selected_jobs, selected_members = selected[0]
    successful |= selected_jobs
    for name in successful:
        require(jobs[name].get("status") == "completed" and jobs[name].get("conclusion") == "success",
                "weekly required job is not successful: " + name)
    for name in skipped:
        require(jobs[name].get("status") == "completed" and jobs[name].get("conclusion") == "skipped",
                "unexpected weekly job result: " + name)
    for marker, members in (("race", RACE_JOBS), ("filesystem", {"filesystem (ext4)", "filesystem (xfs)"})):
        if marker in jobs:
            require(not (members & jobs.keys()) and jobs[marker].get("status") == "completed"
                    and jobs[marker].get("conclusion") == "skipped", "unexpected weekly matrix family")
        else:
            require(all(jobs[name].get("status") == "completed" and jobs[name].get("conclusion") == "skipped"
                        for name in members), "unexpected weekly matrix job result")
    require(jobs["deep"].get("status") == "completed" and jobs["deep"].get("conclusion") == "skipped",
            "weekly deep qualification must be skipped")
    for family, marker, members in (("qualification", "qualification", NATIVE_JOBS),
                                    ("application-qualification", "application-qualification", APPLICATION_JOBS)):
        if family == selected_marker:
            continue
        if marker in jobs:
            require(not (members & jobs.keys()) and jobs[marker].get("status") == "completed"
                    and jobs[marker].get("conclusion") == "skipped", "unexpected weekly qualification family")
        else:
            require(all(jobs[name].get("status") == "completed" and jobs[name].get("conclusion") == "skipped"
                        for name in members), "unexpected weekly qualification job result")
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
        require_prepared_component_reconstruction(work, revision, run, attempt, index, archive)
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
    require_prepared_component_reconstruction(work, revision, run, attempt, index, archive)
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
