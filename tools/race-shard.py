#!/usr/bin/env python3
"""Run a deterministic, exhaustive shard of the default Go race suite."""

import argparse
import json
import re
import subprocess
from collections import defaultdict


TEST_NAME = re.compile(r"(?:Test|Example|Fuzz)\w*\Z")
BENCH_NAME = re.compile(r"Benchmark\w*\Z")

# Rounded durations of costly top-level tests on native race CI. These
# are scheduling estimates only; every discovered test (including unknown
# new names) is required, with no change to the package timeout. Keep the
# slow process-interruption and capacity tests on different workers.
COST = {
    "TestAcquisitionPrepublicationFaultAndKill": 210,
    "TestMediaProtectionDurableRecovery": 110,
    "TestPassthroughReplacementRecovery": 85,
    "TestFullIdentityCapacityKnownWork": 80,
    "TestMissingRepairRestarts": 40,
    "TestCapacityLimitedConflictRecovery": 65,
    "TestCapacityNeutralIdentitySnapshot": 35,
    "TestRepairRawRemovalUncertainEvidence": 35,
    "TestUpstreamReplacementRecovery": 30,
    "TestCorruptCodecConfigurationNative": 25,
    "TestAcquisitionPublicationRestarts": 25,
    "TestRepairCancellationRestartEvidence": 25,
    "TestRSSPlayableArchiveTLSLifecycle": 20,
    "TestMediaProtectionInterruptedBackupRestore": 20,
    "TestDeletionInterruptionRecovery": 20,
    "TestMissingRepairRefusesChangedEvidence": 20,
    "TestRSSRetainsEffectiveMediaProtection": 20,
    "TestRSSSlowTLSStreamDeadlineAndDisconnect": 20,
    "TestCopiedRepairJournalAllowsCatalogueOnlyUpgrade": 20,
    "TestMissingRepairPreviewInterruptions": 20,
    "TestUpgradeUnknownScratchScoped": 20,
    "TestForeignDirectoryInventoryBudgetScope": 90,
}


def cost(test):
    return COST.get(test[1], 5)


def discover():
    # Use the race-instrumented test binaries themselves, so Go's build tags,
    # package discovery, examples and fuzz seed tests determine the inventory.
    result = subprocess.run(
        ["go", "test", "-race", "-json", "-list", ".", "./..."],
        check=True, text=True, stdout=subprocess.PIPE,
    )
    tests = set()
    for line in result.stdout.splitlines():
        event = json.loads(line)
        if event.get("Action") != "output":
            continue
        name = event["Output"].rstrip("\n")
        if TEST_NAME.fullmatch(name):
            item = (event["Package"], name)
            if item in tests:
                raise ValueError(f"duplicate test inventory entry: {item}")
            tests.add(item)
        elif BENCH_NAME.fullmatch(name):
            # A normal go test invocation does not execute benchmarks.
            continue
        elif name.startswith(("ok \t", "ok  \t", "?", "PASS")) or not name:
            continue
        else:
            raise ValueError(f"unexpected go test inventory output: {name!r}")
    if not tests:
        raise ValueError("empty race test inventory")
    return sorted(tests)


def partition(tests, count):
    if not 1 <= count <= len(tests):
        raise ValueError("invalid shard count")
    shards = [[] for _ in range(count)]
    loads = [0] * count
    for test in sorted(tests, key=lambda test: (-cost(test), test)):
        i = min(range(count), key=lambda i: (loads[i], i))
        shards[i].append(test)
        loads[i] += cost(test)
    shards = [sorted(shard) for shard in shards]
    combined = [test for shard in shards for test in shard]
    if not all(shards) or len(combined) != len(tests) or sorted(combined) != sorted(tests):
        raise ValueError("race shards do not exactly cover inventory")
    return shards


def run_package(package, names, timeout):
    # Anchor the top-level selector; Go runs all subtests and fuzz seeds of
    # the selected tests. Check actual run events rather than accepting a
    # successful invocation that selected no tests.
    pattern = "^(" + "|".join(re.escape(name) for name in names) + ")$"
    cmd = ["go", "test", "-race", "-count=1", f"-timeout={timeout}",
           "-json", "-run", pattern, package]
    seen = set()
    with subprocess.Popen(cmd, text=True, stdout=subprocess.PIPE) as process:
        for line in process.stdout:
            event = json.loads(line)
            name = event.get("Test", "")
            if event.get("Action") == "run" and name and "/" not in name:
                seen.add(name)
            if event.get("Action") == "output":
                print(event["Output"], end="", flush=True)
        if process.wait():
            raise subprocess.CalledProcessError(process.returncode, cmd)
    if seen != set(names):
        raise ValueError(f"race execution differs from inventory in {package}: "
                         f"missing={sorted(set(names) - seen)}, "
                         f"unexpected={sorted(seen - set(names))}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("shard", type=int, help="zero-based shard index")
    parser.add_argument("count", type=int, help="total number of shards")
    parser.add_argument("--timeout", default="8m", help="per-package Go test timeout")
    parser.add_argument("--plan", action="store_true", help="print selection only")
    args = parser.parse_args()
    if not 0 <= args.shard < args.count:
        parser.error("shard index is outside the partition")
    inventory = discover()
    shards = partition(inventory, args.count)
    selected = shards[args.shard]
    print(f"Race inventory: {len(inventory)} tests; shard {args.shard + 1}/{args.count}: "
          f"{len(selected)} tests; estimated cost {sum(map(cost, selected))}s", flush=True)
    packages = defaultdict(list)
    for package, name in selected:
        print(f"{package} {name}", flush=True)
        packages[package].append(name)
    if not args.plan:
        for package, names in packages.items():
            run_package(package, names, args.timeout)


if __name__ == "__main__":
    main()
