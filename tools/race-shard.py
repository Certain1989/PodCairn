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
    "TestAcquisitionPrepublicationFaultAndKill": 300,
    "TestPassthroughReplacementRecovery": 120,
    "TestMediaProtectionDurableRecovery": 115,
    "TestArtworkIntentRecovery": 80,
    "TestUpstreamPreviewInterruption": 70,
    "TestFullIdentityCapacityKnownWork": 70,
    "TestDamagedRepairExchangeRestarts": 70,
    "TestUpgradeUnknownScratchScoped": 65,
    "TestCapacityLimitedConflictRecovery": 55,
    "TestMissingRepairRestarts": 55,
    "TestCopiedRepairJournalAllowsCatalogueOnlyUpgrade": 50,
    "TestRepairRawRemovalUncertainEvidence": 50,
    "TestAcquisitionPublicationRestarts": 45,
    "TestUpstreamReplacementRecovery": 45,
    "TestCapacityNeutralIdentitySnapshot": 40,
    "TestCorruptCodecConfigurationNative": 35,
    "TestForeignScratchInventoryMigrationAndRecovery": 35,
    "TestMediaProtectionInterruptedBackupRestore": 35,
    "TestRepairCancellationRestartEvidence": 35,
    "TestOriginalPublicationVariants": 35,
    "TestMissingRepairPreviewInterruptions": 35,
    "TestRSSRetainsEffectiveMediaProtection": 30,
    "TestDeletionInterruptionRecovery": 30,
    "TestProtectedPromotionRecovery": 30,
    "TestUnreadableOwnedStageScopedRecovery": 30,
    "TestRSSPlayableArchiveTLSLifecycle": 30,
    "TestMissingRepairRefusesChangedEvidence": 30,
    "TestNativeSchedulerServicesOverduePollsAndQueuedWork": 30,
    "TestRSSObsoleteNoteHistory": 25,
    "TestUpstreamRepairRejectsStaleAndUnavailable": 25,
    "TestCopiedPreviouslyHeldV3DeletionUpgrade": 25,
    "TestOfflineVerifyNeverRecoversPublication": 25,
    "TestLargeCompanionBackupRestore": 25,
    "TestAcquisitionProcessKill": 20,
    "TestAdverseMediaNative": 20,
    "TestMissingRepairCopiedIntentHeld": 20,
    "TestRSSSlowTLSStreamDeadlineAndDisconnect": 20,
    "TestNativePollPassKeepsBudgetAndActualCursor": 20,
    "TestCompanionRetentionBeyondRSSWorkingSet": 20,
    "TestNativePassthrough": 20,
    "TestDeletionFolderCleanupPreservesUnexpectedEntries": 20,
    "TestFailedRepairPreviewsReleaseReservations": 20,
    "TestV5CompanionVersionMigrationRestore": 20,
    "TestAutomaticCatalogueUpgradeBackupRestore": 20,
    "TestRepairRawRemovalContention": 20,
    "TestPartialRepairCancelRestartAndCopiedHold": 20,
    "TestMediaProtectionGuardRetry": 20,
    "TestCopiedReplacementRetainsDamagedOriginal": 20,
    "TestScheduledVerificationRestartAndRestore": 15,
    "TestNativeVerificationObservations": 15,
    "TestCatalogueV4RollbackAndRetry": 15,
    "TestAlternateAudioFallbackNative": 15,
    "TestLegacyNormalizedRepairOriginalReplacement": 15,
    "TestCompactWitnessOmissionRecovery": 15,
    "TestPassthroughUpstreamExactRepair": 15,
    "TestUpgradeResolvedEmptyAcquisition": 15,
    "TestForeignDirectoryInventoryBudgetScope": 15,
    "TestRecoveryRetryStateRestart": 15,
    "TestPremiumLongBacklog": 15,
    "TestAutomaticCatalogueUpgradeRefusesInsufficientBackupBudget": 15,
    "TestAutomaticCatalogueUpgradeStartup": 15,
    "TestPlayableMP3Native": 15,
    "TestPausedAndRetiredNamespaceRecovery": 15,
    "TestRecoveryLegacyHistoryScope": 15,
    "TestUpgradeResolvedPreparedAcquisition": 15,
    "TestRecoveryUpgradeStaleStagingHold": 15,
    "TestUnresolvedAcquisitionRequiresRestart": 15,
    "TestProtectedOriginalAndCompanionBackupDeletion": 15,
    "TestRecoveryApprovedRepairRechecked": 15,
    "TestMediaHTTPAdmissionNative": 15,
    "TestNativeAddRefreshAcquiresBacklogAndCover": 15,
    "TestCatalogueEpisodeContinuationAndEligibility": 15,
    "TestDeletionRestoreJournalHeld": 15,
    "TestRestoreNativeAcquiredMedia": 15,
    "TestRestoreAdmissionIncludesFinalJournal": 15,
    "TestExplicitCatalogueUpgradePreservesV2": 15,
    "TestAutomaticCatalogueUpgradeRollbackAndReuse": 15,
    "TestRSSManagementConfirmationScope": 15,
    "TestUpgradeResolvedApprovedDeletion": 15,
    "TestOrdinaryEmbeddedArtworkNative": 10,
    "TestOriginalPublicationAndProtectedRetention": 10,
    "TestRestoreNeverCreatedAcquisition": 10,
    "TestID3AdverseChapterGraphNative": 10,
    "TestPublicationFolderHoldBeforeLink": 10,
    "TestV4CompanionVerificationMigration": 10,
    "TestStartupInvalidInitialManagement": 10,
    "TestCompanionVersionRefresh": 10,
    "TestEnvironmentPasswordBackupRestore": 10,
    "TestNativeBacklogContinuesPastTransientFailure": 10,
    "TestFileBackedCompanionLifecycle": 45,
    "TestCompanionFileIntentRecovery": 35,
    "TestCompanionFileNoClobber": 15,
    "TestLargeCompanionArtworkAndChapters": 20,
    "TestLargeWavPackCorrectionNative": 65,
    "TestWavPackCorrectionNative": 15,
    "TestWavPackCorrectionSchemaUpgrade": 25,
}


def cost(test):
    return COST.get(test[1], 2)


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
