#!/usr/bin/env python3
"""Run deterministic, exhaustive, bounded batches of the default Go race suite."""

import argparse
import hashlib
import os
import stat
import time
import json
import re
import subprocess
import sys
from pathlib import Path
from collections import defaultdict

# Isolate the expensive full
# catalogue workloads. The 10k reconciliation test took 615s under race,
# including all ten quiet refreshes, the cap refusal and reopen verification.
# The 5k test reached its second authenticated delivery at the 8m limit,
# with ten quiet refreshes and reopen checks still due. Give those exact
# workloads measured headroom; general shard and application limits remain.
ISOLATED = (
    ("TestPublisherReconciliationScale10000", "15m"),
    # Measured up to 462s, close to its former 8m limit.
    ("TestMixedScopedCatalogueScale", "12m"),
    # Measured up to 671s, close to its former 12m limit.
    ("TestPublisherReconciliationScale5000", "15m"),
    # The 1k and subscription registry workloads exhausted complete general
    # shard budgets on slow native runners. Run each alone within 8m.
    ("TestPublisherReconciliationScale1000", "8m"),
    ("TestNativeSubscriptionRegistryBeyondHistoricalLimit", "8m"),
    # Measured up to 385s and 342s of the general 8m.
    ("TestFeedBudgetAtomicAdmission", "12m"),
    ("TestEvidenceCacheFollowsCatalogue", "12m"),
)
# The general shards are weighted from observed native race durations.
# At 24 general shards the estimated loads were already above the 480s
# process deadline (507–509s); an explorer fixture took 268s against a
# 140s estimate and exhausted its shard. Rebalance the measured outliers
# and reserve headroom for runner variance, without changing test limits.
GENERAL_SHARDS = 30
SHARD_COUNT = GENERAL_SHARDS + len(ISOLATED)


def load_names(path):
    names = [line for line in path.read_text().splitlines() if line and not line.startswith("#")]
    if not names or len(names) != len(set(names)) or not all(TEST_NAME.fullmatch(n) for n in names):
        raise ValueError("invalid or duplicate decoder test inventory")
    return frozenset(names)


# Application tests that exercise the exact qualified decoder. Every other test
# starts without it while the native build runs. An unlisted test that needs
# the decoder fails in that early phase; every listed name must exist.
DECODER_PACKAGE = "github.com/Certain1989/PodCairn/pkg/podcairn"
# Split the 30 general shards by measured load: about 500s estimated each.
INDEPENDENT_GENERAL = 20


TEST_NAME = re.compile(r"(?:Test|Example|Fuzz)\w*\Z")
BENCH_NAME = re.compile(r"Benchmark\w*\Z")
DECODER_TESTS = load_names(Path(__file__).with_name("decoder-tests.txt"))


def needs_decoder(test):
    return test[0] == DECODER_PACKAGE and test[1] in DECODER_TESTS


# Shard phases: isolated workloads by their own needs, then the general shards.
PHASES = tuple(("decoder" if name in DECODER_TESTS else "independent") for name, _ in ISOLATED) + \
    ("independent",) * INDEPENDENT_GENERAL + ("decoder",) * (GENERAL_SHARDS - INDEPENDENT_GENERAL)


# The ordinary decoder-dependent tests run in this many jobs beside each other.
DECODER_PARTS = 2


def decoder_part(part):
    """A deterministic share of the decoder tests, balanced by their estimates."""
    require(part in range(DECODER_PARTS), "invalid decoder test part")
    parts, loads = [set() for _ in range(DECODER_PARTS)], [0] * DECODER_PARTS
    for name in sorted(DECODER_TESTS, key=lambda name: (-COST.get(name, UNKNOWN_COST), name)):
        i = min(range(DECODER_PARTS), key=lambda i: (loads[i], i))
        parts[i].add(name)
        loads[i] += COST.get(name, UNKNOWN_COST)
    require(all(parts) and sum(map(len, parts)) == len(DECODER_TESTS) and set().union(*parts) == DECODER_TESTS,
            "decoder test parts do not exactly cover the inventory")
    return parts[part]


def phase_shards(phase):
    return [i for i, value in enumerate(PHASES) if value == phase]


def check_decoder_inventory(tests):
    names = {name for package, name in tests if package == DECODER_PACKAGE}
    missing = sorted(DECODER_TESTS - names)
    require(not missing, f"decoder test inventory names missing tests: {missing}")

# Reviewed timing estimates are data, not a coverage allowlist. Unknown
# tests receive conservative weight and are included in every full plan.
BATCH_TARGET = 210
UNKNOWN_COST = 30


def load_costs(path):
    result = {}
    for line in path.read_text().splitlines():
        if line.startswith("#"):
            continue
        name, value = line.split("\t")
        if not TEST_NAME.fullmatch(name) or name in result or not re.fullmatch(r"[1-9][0-9]{0,3}", value):
            raise ValueError("invalid or duplicate race scheduling estimate")
        result[name] = int(value)
    if not result:
        raise ValueError("empty race scheduling estimates")
    return result


COST = load_costs(Path(__file__).with_name("race-weights.tsv"))


def cost(test):
    return COST.get(test[1], UNKNOWN_COST)


def command(*args, cwd=None):
    return subprocess.check_output(args, cwd=cwd, text=True).strip()


def require(ok, message):
    if not ok:
        raise ValueError(message)


def sha(path):
    require(stat.S_ISREG(path.lstat().st_mode) and path.stat().st_size > 0,
            "missing or non-regular race bundle member")
    with path.open("rb") as f:
        return hashlib.file_digest(f, "sha256").hexdigest()


def source_identity():
    root = Path(command("git", "rev-parse", "--show-toplevel"))
    require(Path.cwd() == root, "run from source root")
    require(not command("git", "status", "--porcelain", "--untracked-files=all", "--ignored"),
            "race source checkout is not clean")
    revision = command("git", "rev-parse", "HEAD")
    require(revision == os.environ.get("PODCAIRN_REVISION", revision), "race checkout revision mismatch")
    go = json.loads(command("go", "env", "-json", "GOVERSION", "GOOS", "GOARCH", "CGO_ENABLED"))
    require(go["GOOS"] == "linux" and go["GOARCH"] == "amd64" and go["CGO_ENABLED"] == "1",
            "race qualification requires native linux/amd64 with cgo")
    return root, dict(revision=revision, tree=command("git", "rev-parse", "HEAD^{tree}"), go=go,
                      run=os.environ.get("GITHUB_RUN_ID", "local"),
                      attempt=os.environ.get("GITHUB_RUN_ATTEMPT", "0"))


def json_stream(data):
    decoder = json.JSONDecoder()
    while data.strip():
        item, end = decoder.raw_decode(data.lstrip())
        yield item
        data = data.lstrip()[end:]


def list_packages(root):
    result = []
    for package in json_stream(command("go", "list", "-race", "-json", "./...")):
        if package.get("TestGoFiles") or package.get("XTestGoFiles"):
            directory = Path(package["Dir"]).relative_to(root).as_posix()
            result.append((package["ImportPath"], directory))
    require(bool(result) and len({p for p, _ in result}) == len(result), "invalid test package inventory")
    return sorted(result)


def listed_tests(binary, directory):
    names = []
    for name in command(str(binary), "-test.list=.", cwd=directory).splitlines():
        if TEST_NAME.fullmatch(name):
            names.append(name)
        elif BENCH_NAME.fullmatch(name) or name == "PASS" or not name:
            continue
        else:
            raise ValueError("unexpected test inventory output")
    require(names and len(names) == len(set(names)), "empty or duplicate test inventory")
    return sorted(names)


def verify_build(binary, package, go):
    # The binary carries its Go build settings; do not infer race mode from its filename.
    info = command("go", "version", "-m", str(binary)).splitlines()
    require(info[0].endswith(": " + go["GOVERSION"]), "race executable toolchain mismatch")
    settings = dict(line.strip()[6:].split("=", 1) for line in info[1:]
                    if line.strip().startswith("build\t") and "=" in line)
    require(all(settings.get(k) == v for k, v in (("-race", "true"), ("GOOS", go["GOOS"]),
                                                 ("GOARCH", go["GOARCH"]), ("CGO_ENABLED", "1"))),
            "race executable build settings mismatch")
    require(any(line.strip() == "path\t" + package + ".test" for line in info[1:]),
            "race executable package mismatch")


def build_bundle(directory):
    root, identity = source_identity()
    directory = directory.resolve()
    require(not directory.is_relative_to(root), "race bundle must be outside source checkout")
    directory.mkdir(mode=0o700)
    started = time.monotonic()
    packages = []
    for i, (package, relative) in enumerate(list_packages(root)):
        binary = directory / f"package-{i}.test"
        subprocess.run(["go", "test", "-race", "-c", "-o", str(binary), package], check=True)
        verify_build(binary, package, identity["go"])
        packages.append(dict(package=package, directory=relative, file=binary.name,
                             sha256=sha(binary), names=listed_tests(binary, root / relative)))
    require(source_identity()[1] == identity, "race source changed during compilation")
    inventory = [(p["package"], name) for p in packages for name in p["names"]]
    check_decoder_inventory(inventory)
    partition(inventory, SHARD_COUNT)
    manifest = directory / "manifest.json"
    manifest.write_text(json.dumps(dict(identity=identity, packages=packages), sort_keys=True) + "\n")
    digest = sha(manifest)
    print(f"Compiled {len(packages)} race packages, {len(inventory)} tests in {time.monotonic()-started:.1f}s; manifest {digest}", flush=True)
    if "GITHUB_OUTPUT" in os.environ:
        with open(os.environ["GITHUB_OUTPUT"], "a") as f:
            f.write(f"manifest={digest}\nproducer-attempt={identity['attempt']}\n"
                    f"independent={json.dumps(phase_shards('independent'), separators=(',', ':'))}\n"
                    f"decoder={json.dumps(phase_shards('decoder'), separators=(',', ':'))}\n")
    return digest


def read_bundle(directory, expected, producer_attempt=None):
    root, identity = source_identity()
    if producer_attempt is not None:
        require(re.fullmatch(r"[1-9][0-9]*", producer_attempt) and producer_attempt == identity["attempt"],
                "race producer is from another attempt; re-run all jobs")
    directory = directory.resolve()
    manifest = directory / "manifest.json"
    require(re.fullmatch(r"[a-f0-9]{64}", expected) and sha(manifest) == expected, "race manifest checksum mismatch")
    value = json.loads(manifest.read_text())
    require(set(value) == {"identity", "packages"} and value["identity"] == identity,
            "race manifest belongs to another revision, attempt or platform")
    packages = value["packages"]
    require(type(packages) is list and packages, "missing race packages")
    require({p["file"] for p in packages} | {"manifest.json"} == {p.name for p in directory.iterdir()},
            "unexpected or missing race bundle file")
    result = {}
    for i, p in enumerate(packages):
        require(set(p) == {"package", "directory", "file", "sha256", "names"}
                and p["file"] == f"package-{i}.test" and p["package"] not in result,
                "invalid race package entry")
        relative = Path(p["directory"])
        cwd = (root / relative).resolve()
        require(not relative.is_absolute() and cwd.is_relative_to(root) and cwd.is_dir(), "invalid race package directory")
        binary = directory / p["file"]
        require(sha(binary) == p["sha256"], "race binary checksum mismatch")
        verify_build(binary, p["package"], identity["go"])
        binary.chmod(0o700)  # artifact transport does not retain Unix mode
        require(listed_tests(binary, cwd) == p["names"], "race binary inventory mismatch")
        result[p["package"]] = (binary, cwd, p["names"])
    return result


def partition(tests, count):
    if not 1 <= count <= len(tests):
        raise ValueError("invalid shard count")
    if count != SHARD_COUNT:
        raise ValueError("race shard count differs from the phase layout")
    shards = [[] for _ in range(count)]
    loads = [0] * count
    remaining = set(tests)
    for i, (name, _) in enumerate(ISOLATED):
        matches = [test for test in remaining if test[1] == name]
        require(len(matches) == 1 and needs_decoder(matches[0]) == (PHASES[i] == "decoder"),
                "missing or ambiguous isolated race workload")
        shards[i].append(matches[0])
        remaining.remove(matches[0])
    general = range(len(ISOLATED), count)
    for test in sorted(remaining, key=lambda test: (-cost(test), test)):
        phase = "decoder" if needs_decoder(test) else "independent"
        i = min((i for i in general if PHASES[i] == phase), key=lambda i: (loads[i], i))
        shards[i].append(test)
        loads[i] += cost(test)
    shards = [sorted(shard) for shard in shards]
    combined = [test for shard in shards for test in shard]
    if not all(shards) or len(combined) != len(tests) or sorted(combined) != sorted(tests):
        raise ValueError("race shards do not exactly cover inventory")
    return shards


def batch_plan(tests):
    """Deterministic package-local batches; expensive tests execute alone."""
    require(tests and len(tests) == len(set(tests)), "invalid race batch inventory")
    groups = defaultdict(list)
    for package, name in tests:
        groups[package].append(name)
    result = []
    for package, names in sorted(groups.items()):
        bins = []
        for name in sorted(names, key=lambda n: (-cost((package, n)), n)):
            weight = cost((package, name))
            for i, (load, batch) in enumerate(bins):
                if load + weight <= BATCH_TARGET:
                    batch.append(name)
                    bins[i] = (load + weight, batch)
                    break
            else:
                bins.append((weight, [name]))
        for load, names in bins:
            require(load <= BATCH_TARGET or len(names) == 1, "unbounded race batch estimate")
            result.append((package, sorted(names)))
    executed = [(package, name) for package, names in result for name in names]
    require(all(names for _, names in result) and sorted(executed) == sorted(tests),
            "race batches do not exactly cover shard inventory")
    return result


# These tests are deliberately exercised in separate actual qualification modes.
DEEP = {"TestCatalogueQueryPlansAtScale", "TestRSSLargeAggregateProofProgress", "TestRSSLargeEpisodeHistory",
        "TestExplorerConcurrentRSSMaintenance",
        "TestCollisionScansBeyondHistoricalDirectoryLimit", "TestRSSCurrentCompanionPages",
        "TestArchiveInventoryBeyondHistoricalLimits", "TestDeletionBeyondHistoricalDirectoryLimit",
        "TestPublisherReconciliationAccumulatedHistory", "TestFeedBudgetRich100000",
        "TestSettingsPerformanceTwoInputs"}
SEPARATE = {
    "TestFeedBudgetRich100000": "opt-in rich publisher feed capacity stress",
    "TestPublisherReconciliationAccumulatedHistory": "opt-in accumulated publisher history stress",
    "TestMediaReaderQualification": "requires disposable distinct-UID reader qualification",
    "TestCatalogueSnapshotMountQualification": "requires disposable mounted snapshot qualification",
    "TestRestoreRemapIdentityQualification": "requires disposable distinct-UID restore qualification",
    "TestCompanionActualFilesystemRepair": "requires an isolated filesystem test mount",
    "TestBtrfsSubvolumes": "requires an isolated filesystem test mount",
    "TestRSSLargeAggregateProofProgress": "opt-in 24 long episode stress",
    "TestRSSLargeEpisodeHistory": "enable large physical-file history stress explicitly",
    "TestCollisionScansBeyondHistoricalDirectoryLimit": "opt-in large physical directory stress",
    "TestDeletionBeyondHistoricalDirectoryLimit": "deep directory qualification",
    "TestWriteReleasedArchive": "opt-in sample archive of a release",
    "TestLargeEpisodeEndToEnd": "requires locally supplied multi-GiB media files",
}
FILESYSTEM = {"TestWriterLockAndRoot", "TestAcquisitionProcessKill", "TestAcquisitionLinkCollisionAtSyscall",
              "TestCompanionFileNoClobber", "TestCompanionFileIntentRecovery", "TestCompanionActualFilesystemRepair",
              "TestCompanionMissingRepairCloneReconciliation", "TestArchiveInventoryBeyondHistoricalLimits",
              "TestLargeCompanionBackupRestore", "TestDeletionInterruptionRecovery",
              "TestRestoreProfileRemap", "TestRestoreRemapPreparedAlias", "TestRestoreRemapRefusalAndInterruption",
              "TestRestoreForwardBaseline", "TestCatalogueSnapshotConcurrentWriter",
              "TestCatalogueSnapshotPublicationRefusals", "TestCatalogueSnapshotEvidence",
              "TestCatalogueSnapshotRetention", "TestCatalogueSnapshotPruneFaults",
              "TestCatalogueSnapshotReserveFailure", "TestCatalogueSnapshotOfflineRecovery",
              "TestCatalogueSnapshotOfflineRecoveryFaults", "TestCatalogueSnapshotOfflineRecoveryCompanionAndIntent",
              "TestVisibleStorageNamespace", "TestVisibleStorageRefusesMixedNamespace",
              "TestVisibleNamespacePreservesForeignHiddenFiles", "TestVisibleNamespaceTransientFiles",
              "TestVisibleNamespaceRejectsOwnedHiddenPaths", "TestVisibleNamespaceProvisionalMarkers",
              "TestProtectedOriginalAndCompanionBackupDeletion",
              "TestSettingsStoreHotJournal", "TestSettingsStoreShortWrite",
              "TestSettingsFutureVersionRecoveryRefusal", "TestSettingsMissingRecovery",
              "TestSettingsExplicitRecoveryPreservesEvidence", "TestBackupOptionalDirectoryReferences",
              "TestBackupRefusesOccupiedDirectoryReferences", "TestBackupDirectoryReferenceAppearsInInventory",
              "TestUnreadableRepairRestarts", "TestUnreadableExtraRepair", "TestBtrfsSubvolumes",
              "TestUnreadableRepairNeedsItsApproval", "TestUnreadableRepairProvesWhatItKept",
              "TestUnreadableRepairKeepsWhatWasChanged", "TestUnreadableExtraProvesWhatItKept"}
# External decoder coverage is mandatory in source-check; a race worker
# may lack a test-only tool, but no other unexpected skip is accepted.
OPTIONAL_MEDIA = re.compile(r"(?:independent (?:ffmpeg|ffprobe|metaflac|iconv|HE-AAC encoder) not installed|optional independent libwavpack decoder not installed)\s*$")


def check_events(events, expected=None, deep=False, filesystem=False, allow_optional_media=False):
    started, terminal, skips = set(), {}, []
    output = defaultdict(list)
    for event in events:
        name = event.get("Test", "")
        if not name:
            continue
        key = (event["Package"], name)
        action = event.get("Action")
        if action == "output":
            output[key].append(event.get("Output", ""))
        elif action == "run":
            if key in started:
                raise ValueError(f"duplicate test start: {key}")
            started.add(key)
        elif action in ("pass", "fail", "skip"):
            if key not in started or key in terminal:
                raise ValueError(f"invalid test terminal result: {key}")
            terminal[key] = action
            if action == "skip":
                skips.append(key)
    if not started or started != set(terminal) or "fail" in terminal.values():
        raise ValueError("incomplete or unsuccessful test execution")
    top = {name for _, name in started if "/" not in name}
    if expected is not None and top != set(expected):
        raise ValueError(f"execution differs from inventory: missing={sorted(set(expected)-top)}, unexpected={sorted(top-set(expected))}")
    if deep and top != DEEP:
        raise ValueError("incomplete deep stress inventory")
    if filesystem and top != FILESYSTEM:
        raise ValueError("incomplete filesystem qualification inventory")
    for package, name in skips:
        print(f"Skipped {package} {name}")
        if not (deep or filesystem) and name in SEPARATE and any(
                line.rstrip().endswith(SEPARATE[name]) for line in output[(package, name)]):
            continue
        if not (deep or filesystem) and allow_optional_media and any(OPTIONAL_MEDIA.search(line) for line in output[(package, name)]):
            print("  External decoder evidence required in source-check")
            continue
        raise ValueError(f"unexpected test skip: {package} {name}")
    print(f"Test results: {len(started)} started; {len(skips)} skipped")


def package_results(events, inventory):
    started, terminal = set(), {}
    for event in events:
        package = event.get("Package")
        require(package in inventory, "unexpected package in ordinary output")
        if event.get("Test"):
            require(package in started and package not in terminal, "test outside package execution")
            continue
        action = event.get("Action")
        if action == "start":
            require(package not in started, "duplicate package start")
            started.add(package)
        elif action in ("pass", "fail", "skip"):
            require(package in started and package not in terminal, "invalid package terminal result")
            terminal[package] = action
    require(started == set(inventory) and set(terminal) == started, "incomplete package inventory")
    # Go coverage can report a successful package with no test files as
    # pass rather than skip. Only compiled no-test packages may skip.
    require(all(terminal[p] == "pass" or (not has_tests and terminal[p] == "skip")
                for p, has_tests in inventory.items()),
            "unsuccessful package execution")


def ordinary_inventory(packages, events):
    inventory = {p["ImportPath"]: bool(p.get("TestGoFiles") or p.get("XTestGoFiles")) for p in packages}
    require(inventory and len(inventory) == len(packages) and any(inventory.values()), "invalid ordinary package inventory")
    package_results(events, inventory)
    names = {p: set() for p in inventory}
    for event in events:
        require(not event.get("Test"), "unexpected execution in test listing")
        if event.get("Action") != "output":
            continue
        name = event.get("Output", "").strip()
        if TEST_NAME.fullmatch(name):
            package = event["Package"]
            require(inventory[package] and name not in names[package], "invalid ordinary test listing")
            names[package].add(name)
    require(all(bool(names[p]) == has_tests for p, has_tests in inventory.items()), "empty ordinary test listing")
    return names


def check_ordinary_events(events, inventory):
    package_results(events, inventory)
    for package, names in inventory.items():
        selected = [e for e in events if e["Package"] == package]
        if names:
            check_events(selected, expected=names)
        else:
            require(not any(e.get("Test") for e in selected), "unexpected test in empty package")


def discover_ordinary(phase=None, part=None):
    packages = list(json_stream(command("go", "list", "-json", "./...")))
    listing = [json.loads(line) for line in command("go", "test", "-json", "-list", ".", "-count=1", "./...").splitlines()]
    return phase_inventory(ordinary_inventory(packages, listing), phase, part)


def phase_inventory(inventory, phase, part=None):
    """The ordinary tests one phase runs: all of them, or one side of the split."""
    require((part is not None) == (phase == "decoder"), "the decoder phase runs in parts")
    check_decoder_inventory([(package, name) for package, names in inventory.items() for name in names])
    if phase is None:
        return inventory
    require(phase in ("independent", "decoder"), "invalid test phase")
    if phase == "decoder":
        return {DECODER_PACKAGE: decoder_part(part)}
    return {package: {name for name in names if not needs_decoder((package, name))}
            for package, names in inventory.items()}


def decoder_phase_environment(phase):
    decoder = os.environ.get("PODCAIRN_TEST_DECODER")
    if phase == "decoder":
        require(bool(decoder) and Path(decoder).is_absolute(), "the decoder phase requires the qualified test decoder")
    else:
        require(decoder is None, "the independent phase must run without a test decoder")


def check_race_events(events, package, names):
    require(events and len(names) == len(set(names)) and names, "empty or duplicate race batch inventory")
    require(all(isinstance(e, dict) and e.get("Package") == package
                and e.get("Action") in ("start", "run", "pause", "cont", "output", "pass", "fail", "skip")
                and isinstance(e.get("Test", ""), str) for e in events), "malformed or foreign race output")
    require(events[0]["Action"] == "start" and not events[0].get("Test")
            and events[-1]["Action"] == "pass" and not events[-1].get("Test"),
            "missing complete successful race package execution")
    expected = set(names)
    require(all(not e.get("Test") or e["Test"].split("/", 1)[0] in expected for e in events),
            "unexpected test or subtest in race batch")
    package_results(events, {package: True})
    check_events(events, names, allow_optional_media=True)


def run_package(package, binary, cwd, names, timeout):
    # Go normally executes from the package directory. Preserve that and its
    # JSON protocol, test flags, self-spawned helpers and fuzz seed execution.
    pattern = "^(" + "|".join(re.escape(name) for name in names) + ")$"
    cmd = ["go", "tool", "test2json", "-t", "-p", package, str(binary),
           "-test.v=test2json", "-test.paniconexit0", "-test.count=1", f"-test.timeout={timeout}", "-test.run=" + pattern]
    events = []
    with subprocess.Popen(cmd, cwd=cwd, text=True, stdout=subprocess.PIPE) as process:
        for line in process.stdout:
            event = json.loads(line)
            require(isinstance(event, dict), "malformed race event")
            events.append(event)
            if event.get("Action") == "output":
                print(event["Output"], end="", flush=True)
        if process.wait():
            raise subprocess.CalledProcessError(process.returncode, cmd)
    check_race_events(events, package, names)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("shard", type=int, nargs="?", help="zero-based shard index")
    parser.add_argument("count", type=int, nargs="?", default=SHARD_COUNT, help="total number of shards")
    parser.add_argument("--timeout", default="8m", help="per-package Go test timeout")
    parser.add_argument("--plan", action="store_true", help="print selection only")
    parser.add_argument("--build-bundle", type=Path)
    parser.add_argument("--bundle", type=Path)
    parser.add_argument("--manifest-sha256")
    parser.add_argument("--producer-attempt")
    parser.add_argument("--check-events", type=Path)
    parser.add_argument("--ordinary", action="store_true")
    parser.add_argument("--deep", action="store_true")
    parser.add_argument("--filesystem", action="store_true")
    parser.add_argument("--selector", choices=("deep", "filesystem", "decoder"))
    parser.add_argument("--phase", choices=("independent", "decoder"))
    parser.add_argument("--part", type=int, help="one part of the ordinary decoder phase")
    args = parser.parse_args()
    if args.selector:
        names = {"deep": DEEP, "filesystem": FILESYSTEM, "decoder": DECODER_TESTS}[args.selector]
        if args.part is not None:
            require(args.selector == "decoder", "only the decoder tests run in parts")
            names = decoder_part(args.part)
        print("^(" + "|".join(sorted(names)) + ")$")
        return
    if args.check_events:
        events = [json.loads(line) for line in args.check_events.read_text().splitlines()]
        if args.ordinary:
            require(not (args.deep or args.filesystem), "conflicting test accounting modes")
            if args.phase:
                decoder_phase_environment(args.phase)
            check_ordinary_events(events, discover_ordinary(args.phase, args.part))
        else:
            check_events(events, deep=args.deep, filesystem=args.filesystem)
        return
    if args.build_bundle:
        build_bundle(args.build_bundle)
        return
    if args.shard is None or args.count != SHARD_COUNT or not 0 <= args.shard < args.count or not args.bundle or not args.manifest_sha256:
        parser.error("a verified bundle and valid shard are required")
    require(args.phase == PHASES[args.shard], "race shard belongs to another phase")
    decoder_phase_environment(args.phase)
    packages = read_bundle(args.bundle, args.manifest_sha256, args.producer_attempt)
    inventory = [(p, name) for p, (_, _, names) in packages.items() for name in names]
    check_decoder_inventory(inventory)
    selected = partition(inventory, args.count)[args.shard]
    print(f"Race inventory: {len(inventory)} tests; {args.phase} shard {args.shard + 1}/{args.count}: "
          f"{len(selected)} tests; estimated cost {sum(map(cost, selected))}s", flush=True)
    for package, name in selected:
        print(f"{package} {name}", flush=True)
    timeout = args.timeout
    if args.shard < len(ISOLATED):
        name, timeout = ISOLATED[args.shard]
        require(len(selected) == 1 and selected[0][1] == name,
                "isolated race workload must execute alone")
        plan = [(selected[0][0], [name])]
    else:
        plan = batch_plan(selected)
    for i, (package, names) in enumerate(plan, 1):
        print(f"Race batch {i}/{len(plan)}: {package}, {len(names)} tests, "
              f"estimate {sum(cost((package, n)) for n in names)}s, deadline {timeout}", flush=True)
        if not args.plan:
            binary, cwd, _ = packages[package]
            try:
                run_package(package, binary, cwd, names, timeout)
            except (ValueError, subprocess.SubprocessError):
                remaining = sum(len(batch) for _, batch in plan[i:])
                print(f"Race batch {i}/{len(plan)} failed; {remaining} later tests not run", file=sys.stderr, flush=True)
                raise


if __name__ == "__main__":
    main()
