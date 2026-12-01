#!/usr/bin/env python3
"""Run a deterministic, exhaustive shard of the default Go race suite."""

import argparse
import json
import re
import subprocess
import sys
from pathlib import Path
from collections import defaultdict


TEST_NAME = re.compile(r"(?:Test|Example|Fuzz)\w*\Z")
BENCH_NAME = re.compile(r"Benchmark\w*\Z")

# Rounded durations of costly top-level tests on native race CI. These
# are scheduling estimates only; every discovered test (including unknown
# new names) is required, with no change to the package timeout. Keep the
# slow process-interruption and capacity tests on different workers.
COST = {
    "TestCompanionAcquisitionCloneReconciliation": 110,
    "TestCompanionRepairCloneReconciliation": 105,
    "TestCompanionMissingRepairCloneReconciliation": 30,
    "TestLargeSubtitleTranscriptsNative": 100,
    "TestLargeHTMLTranscriptNative": 55,
    "TestLargeEncodedJSONTranscriptNative": 40,
    "TestArtworkIntentRecovery": 300,
    "TestAcquisitionPrepublicationKill": 280,
    "TestPassthroughReplacementRecovery": 275,
    "TestAcquisitionPrepublicationFault": 240,
    "TestDamagedRepairExchangeRestarts": 240,
    "TestMediaProtectionDurableRecovery": 220,
    "TestCompanionFileRepairInterruption": 205,
    "TestUpgradeUnknownScratchScoped": 205,
    "TestMissingRepairRestarts": 200,
    "TestOriginalPublicationVariants": 175,
    "TestAcquisitionPublicationRestarts": 150,
    "TestUpstreamPreviewInterruption": 135,
    "TestCorruptCodecConfigurationNative": 115,
    "TestRepairRawRemovalUncertainEvidence": 110,
    "TestCopiedRepairJournalAllowsCatalogueOnlyUpgrade": 105,
    "TestFileBackedCompanionLifecycle": 100,
    "TestRepairCancellationRestartEvidence": 100,
    "TestMissingRepairRefusesChangedEvidence": 95,
    "TestCompanionBlobExactBackupRepair": 90,
    "TestCompanionFileIntentRecovery": 85,
    "TestDeletionInterruptionRecovery": 85,
    "TestForeignScratchInventoryMigrationAndRecovery": 85,
    "TestUnreadableOwnedStageScopedRecovery": 85,
    "TestCopiedReplacementRetainsDamagedOriginal": 80,
    "TestMediaProtectionInterruptedBackupRestore": 80,
    "TestProtectedPromotionRecovery": 80,
    "TestMissingRepairCopiedIntentHeld": 75,
    "TestOfflineVerifyNeverRecoversPublication": 75,
    "TestAcquisitionProcessKill": 70,
    "TestFullIdentityCapacityKnownWork": 70,
    "TestRSSRetainsEffectiveMediaProtection": 70,
    "TestHTTPOnlyCompanionFileJournalRecovery": 65,
    "TestLargeCompanionArtworkAndChapters": 65,
    "TestLargeWavPackCorrectionNative": 65,
    "TestCapacityNeutralIdentitySnapshot": 60,
    "TestCompactWitnessOmissionRecovery": 60,
    "TestCompanionFileRepairNative": 60,
    "TestMissingRepairPreviewInterruptions": 60,
    "TestV5CompanionVersionMigrationRestore": 60,
    "TestAutomaticCatalogueUpgradeBackupRestore": 55,
    "TestCapacityLimitedConflictRecovery": 55,
    "TestAutomaticCatalogueUpgradeStartup": 50,
    "TestCopiedPreviouslyHeldV3DeletionUpgrade": 50,
    "TestDeletionRestoreJournalHeld": 50,
    "TestNativePassthrough": 50,
    "TestPartialRepairCancelRestartAndCopiedHold": 50,
    "TestBackupInternalReferenceRebased": 45,
    "TestCompanionFileRepairCopiedJournalHeld": 45,
    "TestMediaHTTPAdmissionNative": 45,
    "TestOriginalPublicationAndProtectedRetention": 45,
    "TestRecoveryApprovedRepairRechecked": 45,
    "TestUpstreamReplacementRecovery": 45,
    "TestWavPackCorrectionNative": 45,
    "TestAdverseMediaNative": 40,
    "TestDeletionFolderCleanupPreservesUnexpectedEntries": 40,
    "TestEnvironmentPasswordBackupRestore": 40,
    "TestLargeCompanionBackupRestore": 40,
    "TestLargeJSONTranscriptNative": 40,
    "TestOrdinaryEmbeddedArtworkNative": 40,
    "TestProtectedOriginalAndCompanionBackupDeletion": 40,
    "TestRestoreAdmissionIncludesFinalJournal": 40,
    "TestRestoreNeverCreatedAcquisition": 40,
    "TestStartupInvalidInitialManagement": 40,
    "TestAlternateAudioFallbackNative": 35,
    "TestAutomaticCatalogueUpgradeRollbackAndReuse": 35,
    "TestPlayableMP3Native": 35,
    "TestRestoreNativeAcquiredMedia": 35,
    "TestV4CompanionVerificationMigration": 35,
    "TestCatalogueV4RollbackAndRetry": 30,
    "TestCompactPartialWitnessRecovery": 30,
    "TestExplicitCatalogueUpgradePreservesV2": 30,
    "TestFailedRepairPreviewsReleaseReservations": 30,
    "TestLargeEncodedCompanionTranscript": 30,
    "TestLegacyNormalizedRepairOriginalReplacement": 30,
    "TestMediaProtectionGuardRetry": 30,
    "TestNativeSchedulerServicesOverduePollsAndQueuedWork": 30,
    "TestPassthroughUpstreamExactRepair": 30,
    "TestPublicationFolderHoldBeforeLink": 30,
    "TestRSSPlayableArchiveTLSLifecycle": 30,
    "TestRecoveryLegacyHistoryScope": 30,
    "TestRecoveryRetryStateRestart": 30,
    "TestRepairRawRemovalContention": 30,
    "TestHTTPOnlyCompanionEncoding": 25,
    "TestRSSObsoleteNoteHistory": 25,
    "TestUpstreamRepairRejectsStaleAndUnavailable": 25,
    "TestWavPackCorrectionSchemaUpgrade": 25,
    "TestCompanionRetentionBeyondRSSWorkingSet": 20,
    "TestNativePollPassKeepsBudgetAndActualCursor": 20,
    "TestRSSSlowTLSStreamDeadlineAndDisconnect": 20,
    "TestAutomaticCatalogueUpgradeRefusesInsufficientBackupBudget": 15,
    "TestCatalogueEpisodeContinuationAndEligibility": 15,
    "TestCompanionFileNoClobber": 15,
    "TestForeignDirectoryInventoryBudgetScope": 15,
    "TestNativeAddRefreshAcquiresBacklogAndCover": 15,
    "TestNativeVerificationObservations": 15,
    "TestPausedAndRetiredNamespaceRecovery": 15,
    "TestPremiumLongBacklog": 15,
    "TestRSSManagementConfirmationScope": 15,
    "TestRecoveryUpgradeStaleStagingHold": 15,
    "TestScheduledVerificationRestartAndRestore": 15,
    "TestUnresolvedAcquisitionRequiresRestart": 15,
    "TestUpgradeResolvedApprovedDeletion": 15,
    "TestUpgradeResolvedEmptyAcquisition": 15,
    "TestUpgradeResolvedPreparedAcquisition": 15,
    "TestCompanionVersionRefresh": 10,
    "TestID3AdverseChapterGraphNative": 10,
    "TestNativeBacklogContinuesPastTransientFailure": 10,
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


# These tests are deliberately exercised in separate actual qualification modes.
DEEP = {"TestRSSLargeAggregateProofProgress", "TestRSSLargeEpisodeHistory",
        "TestCollisionScansBeyondHistoricalDirectoryLimit", "TestRSSCurrentCompanionPages",
        "TestArchiveInventoryBeyondHistoricalLimits"}
SEPARATE = {"TestCompanionActualFilesystemRepair"} | (DEEP - {"TestRSSCurrentCompanionPages", "TestArchiveInventoryBeyondHistoricalLimits"})
# External decoder coverage is mandatory in source-check; a race worker
# may lack a test-only tool, but no other unexpected skip is accepted.
OPTIONAL_MEDIA = re.compile(r"(?:independent (?:ffmpeg|ffprobe|metaflac|iconv|HE-AAC encoder) not installed|optional independent libwavpack decoder not installed)\s*$")


def check_events(events, expected=None, deep=False, allow_optional_media=False):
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
            if key in terminal:
                raise ValueError(f"duplicate test terminal result: {key}")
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
    for package, name in skips:
        print(f"Skipped {package} {name}")
        if not deep and name in SEPARATE:
            continue
        if not deep and allow_optional_media and any(OPTIONAL_MEDIA.search(line) for line in output[(package, name)]):
            print("  External decoder evidence required in source-check")
            continue
        raise ValueError(f"unexpected test skip: {package} {name}")
    print(f"Test results: {len(started)} started; {len(skips)} skipped")


def run_package(package, names, timeout):
    # Anchor the top-level selector; Go runs all subtests and fuzz seeds of
    # the selected tests. Check actual run events rather than accepting a
    # successful invocation that selected no tests.
    pattern = "^(" + "|".join(re.escape(name) for name in names) + ")$"
    cmd = ["go", "test", "-race", "-count=1", f"-timeout={timeout}",
           "-json", "-run", pattern, package]
    events = []
    seen = set()
    with subprocess.Popen(cmd, text=True, stdout=subprocess.PIPE) as process:
        for line in process.stdout:
            event = json.loads(line)
            events.append(event)
            name = event.get("Test", "")
            if event.get("Action") == "run" and name and "/" not in name:
                seen.add(name)
            if event.get("Action") == "output":
                print(event["Output"], end="", flush=True)
        if process.wait():
            raise subprocess.CalledProcessError(process.returncode, cmd)
    check_events(events, names, allow_optional_media=True)
    if seen != set(names):
        raise ValueError(f"race execution differs from inventory in {package}: "
                         f"missing={sorted(set(names) - seen)}, "
                         f"unexpected={sorted(seen - set(names))}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("shard", type=int, nargs="?", help="zero-based shard index")
    parser.add_argument("count", type=int, nargs="?", help="total number of shards")
    parser.add_argument("--timeout", default="8m", help="per-package Go test timeout")
    parser.add_argument("--plan", action="store_true", help="print selection only")
    parser.add_argument("--check-events", type=Path)
    parser.add_argument("--deep", action="store_true")
    args = parser.parse_args()
    if args.check_events:
        check_events((json.loads(line) for line in args.check_events.read_text().splitlines()), deep=args.deep)
        return
    if args.shard is None or args.count is None or not 0 <= args.shard < args.count:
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
