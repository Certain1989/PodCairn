#!/usr/bin/env python3
"""Run a deterministic, exhaustive shard of the default Go race suite."""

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
    ("TestMixedScopedCatalogueScale", "8m"),
    ("TestPublisherReconciliationScale5000", "12m"),
    # The 1k and subscription registry workloads exhausted complete general
    # shard budgets on slow native runners. Run each alone within 8m.
    ("TestPublisherReconciliationScale1000", "8m"),
    ("TestNativeSubscriptionRegistryBeyondHistoricalLimit", "8m"),
)
# The general shards are weighted from observed native race durations.
# At 24 general shards the estimated loads were already above the 480s
# process deadline (507–509s); an explorer fixture took 268s against a
# 140s estimate and exhausted its shard. Rebalance the measured outliers
# and reserve headroom for runner variance, without changing test limits.
GENERAL_SHARDS = 32
SHARD_COUNT = GENERAL_SHARDS + len(ISOLATED)


TEST_NAME = re.compile(r"(?:Test|Example|Fuzz)\w*\Z")
BENCH_NAME = re.compile(r"Benchmark\w*\Z")

# Rounded durations of costly top-level tests on native race CI. These
# are scheduling estimates only; every discovered test (including unknown
# new names) is required. Keep the
# slow process-interruption and capacity tests on different workers.
COST = {
    "TestCompanionAcquisitionCloneReconciliation": 110,
    "TestCompanionRepairCloneReconciliation": 105,
    "TestCompanionMissingRepairCloneReconciliation": 30,
    "TestLargeSubtitleTranscriptsNative": 100,
    "TestLargeHTMLTranscriptNative": 55,
    "TestArchiveVerificationCoverageAndOutcomes": 40,
    "TestHTMLProjectionCancellation": 10,
    "TestCompanionAssetsNative": 30,
    "TestLargeEncodedJSONTranscriptNative": 40,
    "TestArtworkIntentRecovery": 300,
    # The 33 kill boundaries took 326s in native race CI. Independent
    # raw/stage/finalize groups retain every boundary with headroom.
    "TestAcquisitionPrepublicationKillRaw": 110,
    "TestAcquisitionPrepublicationKillStage": 135,
    "TestAcquisitionPrepublicationKillFinalize": 160,
    "TestPassthroughReplacementRecovery": 165,
    "TestPassthroughReplacementRecoveryRemaining": 180,
    "TestAcquisitionPrepublicationFault": 240,
    "TestDamagedRepairExchangeRestarts": 240,
    "TestMediaProtectionDurableRecovery": 220,
    "TestCompanionFileRepairInterruption": 205,
    "TestRestartUnknownScratchScoped": 205,
    "TestMissingRepairRestarts": 200,
    "TestOriginalPublicationVariants": 175,
    "TestAdditionalPublicationVariants": 70,
    "TestVariablePacketPublicationVariants": 50,
    "TestConfinedDecoderAC3Retention": 75,
    "TestConfinedDecoderProcessLifecycle": 15,
    "TestConfinedDecoderOperationalRecovery": 35,
    "TestConfinedDecoderCancelledAcquisition": 15,
    "TestConfinedDecoderMultipleAudioTracks": 30,
    "TestConfinedDecoderInheritedAS": 15,
    # Full long-media CPU refusal, recovery and RSS proof under race.
    "TestConfinedDecoderInheritedCPU": 150,
    "TestAcquisitionPublicationRestarts": 150,
    "TestUpstreamPreviewInterruption": 135,
    "TestCorruptCodecConfigurationNative": 115,
    "TestRepairRawRemovalUncertainEvidence": 110,
    "TestCopiedRepairJournalRemainsHeldAfterRestart": 105,
    "TestFileBackedCompanionLifecycle": 100,
    "TestRepairCancellationRestartEvidence": 100,
    "TestMissingRepairRefusesChangedEvidence": 95,
    "TestCompanionBlobExactBackupRepair": 90,
    "TestCompanionFileIntentRecovery": 85,
    "TestDeletionInterruptionRecovery": 85,
    "TestForeignScratchInventoryRestartAndRecovery": 85,
    "TestUnreadableOwnedStageScopedRecovery": 85,
    "TestCopiedReplacementRetainsDamagedOriginal": 80,
    "TestMediaProtectionInterruptedBackupRestore": 80,
    "TestProtectedPromotionRecovery": 80,
    "TestMissingRepairCopiedIntentHeld": 75,
    "TestOfflineVerifyNeverRecoversPublication": 75,
    "TestAcquisitionProcessKill": 70,
    "TestArchiveExplorerLargeCatalogue": 320,
    "TestExplorerConcurrentRSSMaintenance": 40,
    "TestPagedMetadataCaptureScopes": 30,
    "TestManagementCaptureWriteObservation": 10,
    "TestFilterPreviewLargeCatalogue": 95,
    "TestStorageOverviewPaginationAndLargeHistory": 120,
    "TestActivityNativeAcquisitionAndPolling": 30,
    "TestBulkLabelSelectionScale": 90,
    "TestBulkManagementSelectionAndOutcomes": 30,
    "TestAdminLabelsManagementAndFilters": 15,
    "TestAdminLabelsBackupAndBounds": 15,
    "TestAdminLabelsDeletionCascade": 10,
    "TestFullIdentityCapacityKnownWork": 100,
    "TestCatalogueAdvisorySizeCorrection": 40,
    "TestRSSRetainsEffectiveMediaProtection": 70,
    "TestHTTPOnlyCompanionFileJournalRecovery": 65,
    "TestLargeCompanionArtworkAndChapters": 65,
    "TestLargeWavPackCorrectionNative": 65,
    "TestCapacityNeutralIdentitySnapshot": 60,
    "TestCompactWitnessOmissionRecovery": 60,
    "TestCompanionFileRepairNative": 60,
    "TestMissingRepairPreviewInterruptions": 60,
    "TestCompanionVersionRestartRestore": 60,
    "TestCapacityLimitedConflictRecovery": 55,
    "TestCopiedPreviouslyHeldDeletionRestart": 50,
    "TestDeletionRestoreJournalHeld": 50,
    "TestNativePassthrough": 50,
    "TestPartialRepairCancelRestartAndCopiedHold": 50,
    "TestBackupInternalReferenceRebased": 45,
    "TestCompanionFileRepairCopiedJournalHeld": 45,
    "TestMediaHTTPAdmissionNative": 45,
    "TestOriginalPublicationAndProtectedRetention": 45,
    "TestRecoveryApprovedRepairRechecked": 45,
    "TestUpstreamReplacementRecovery": 70,
    "TestWavPackCorrectionNative": 45,
    "TestAdverseMediaNative": 60,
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
    "TestPlayableMP3Native": 35,
    "TestRestoreNativeAcquiredMedia": 35,
    "TestCompanionVerificationAfterRestart": 35,
    "TestCatalogueSchemaRegistry": 35,
    "TestCatalogueSyntheticForwardTransition": 40,
    "TestCatalogueUnsupportedVersionRefused": 30,
    "TestHeadlessManagementUsesSameState": 25,
    "TestCatalogueRefreshRedactionSurvivesRestart": 40,
    "TestNearCapLegacyPressureAndAdmission": 30,
    "TestCredentialCrossFieldAndSlugRedaction": 20,
    "TestUnboundHTTPManagementCannotMutate": 10,
    "TestProtectedRouteInventory": 10,
    "TestProxyAndCSRF": 10,
    "TestCompactPartialWitnessRecovery": 30,
    "TestFailedRepairPreviewsReleaseReservations": 45,
    "TestLargeEncodedCompanionTranscript": 30,
    "TestMediaProtectionGuardRetry": 30,
    "TestNativeSchedulerServicesOverduePollsAndQueuedWork": 70,
    "TestCombinedNativePressure": 55,
    "TestConcurrentAddImportPauseDuringPoll": 25,
    "TestSchedulerSIGTERMDuringMedia": 25,
    "TestDeletionRemainingPlanAndFullCompletion": 15,
    "TestDeletionBatchRechecksPreparedEvidence": 22,
    "TestDeletionWorkerCatalogueWaitAndCancellation": 5,
    "TestNativeLargeDeletionKeepsPolling": 110,
    "TestOPMLPagedSnapshotRejectsChangedEvidence": 20,
    "TestOPMLCaptureObserverScope": 4,
    "TestOPMLWriteObservation": 12,
    "TestOPMLPagedSnapshotMaintenanceWrites": 125,
    "TestRSSCountSelectedExpensiveProof": 32,
    "TestRSSCountSelectedOrdinaryFallback": 40,
    "TestOPMLPagedSnapshotSchedulerAdmission": 90,
    "TestPassthroughUpstreamExactRepair": 30,
    "TestPublicationFolderHoldBeforeLink": 30,
    "TestRSSPlayableArchiveTLSLifecycle": 75,
    "TestRSSURLCredentialLifecycle": 40,
    "TestRSSGrantCapacity": 12,
    "TestRSSURLRotationAdmission": 12,
    "TestRecoveryLegacyHistoryScope": 30,
    "TestRecoveryRetryStateRestart": 30,
    "TestRepairRawRemovalContention": 30,
    "TestHTTPOnlyCompanionEncoding": 30,
    "TestCompanionGIFCompleteFrames": 13,
    "TestRSSObsoleteNoteHistory": 90,
    "TestUpstreamRepairRejectsStaleAndUnavailable": 25,
    "TestWavPackCompanionJournalRestart": 25,
    "TestCompanionRetentionBeyondRSSWorkingSet": 45,
    "TestNativePollPassKeepsBudgetAndActualCursor": 60,
    "TestSchedulerKeysetWalkMutationAndWrap": 5,
    "TestNativeRetryLazyFailedPersistence": 5,
    "TestDueCompanionDiscoveryAcrossPages": 40,
    # Measured scale regressions; keep exhaustive inventory and timeouts.
    # Full reconciliation scale cases are isolated above.
    # Measured 53s / 23s / 24s for the semantic, artwork and advisory
    # lifecycle regressions; retain headroom for runner variation.
    "TestRSSSemanticFixtureDelivery": 135,
    "TestMediaRSSArtworkRolesRestore": 30,
    # Populated physical/logical/remapped restore took 70s in a complete
    # race run and was still active after 78s on a timed-out shard.
    # Account for the full matrix instead of the default two seconds.
    "TestTrustedNetworkPopulatedRestore": 145,
    # Measured 8.56s for the deletion rollback/restart regression.
    "TestDeletionDeclarationCascadeRollback": 12,
    "TestMalformedAdvisoryLengthDoesNotStarveFeed": 30,
    "TestFeedPrivacyBeforeAllocation": 15,
    "TestFeedRelativeNoteScopeArchive": 12,
    "TestRepeatedItemAdvisoryLifecycle": 10,
    "TestMediaRSSArchiveLifecycle": 10,
    "TestMalformedAdvisoryUnknownTransport": 9,
    "TestFeedScopedBaseArchiveLifecycle": 6,
    "TestEquivalentStandardEnclosureArchiveLifecycle": 6,
    "TestCompactIdentityBeyondHistoricalLimit": 70,
    "TestPrivateLocatorRetentionBeyondHistoricalLimits": 190,
    "TestCatalogueLabelProjectionMatchesFull": 8,
    "TestCatalogueOverviewResumesAtLastComplete": 5,
    "TestRSSLargeCompletePrivateEvidence": 45,

    "TestCompanionOverflowWitnessHistory": 10,
    "TestDistinctCompanionOverflowRecovery": 8,
    "TestNativeOPMLAdmittedAssembly": 5,
    "TestRSSCaptionDeclarationFidelity": 28,
    "TestRSSPublisherMetadataSemanticProjection": 28,
    "TestIndependentAdditionalAudio": 35,
    "TestIndependentInlineChapterImageCache": 22,
    "TestIndependentShowArtworkRoles": 32,
    "TestIndependentSubtitleAndLargeText": 55,
    "TestRSSLongGenericProofProgress": 28,
    "TestRSSLongAssemblyPreemption": 6,
    "TestRSSUnlinkedStaging": 5,
    "TestRSSAdaptiveLongAdmission": 8,
    "TestRSSSlowTLSStreamDeadlineAndDisconnect": 35,
    "TestCatalogueEpisodeContinuationAndEligibility": 15,
    "TestCompanionFileNoClobber": 15,
    # Independently measured podcast/staging cases took 191s/149s on a
    # slow race runner; the root case was still active after 124s. Schedule
    # each full-size fixture separately with headroom, not one 8m process.
    "TestForeignPodcastDirectoryInventoryBudgetScope": 220,
    "TestForeignStagingDirectoryInventoryBudgetScope": 180,
    "TestForeignRootDirectoryInventoryBudgetScope": 220,
    "TestNativeAddRefreshAcquiresBacklogAndCover": 25,
    "TestNativeVerificationObservations": 30,
    "TestPausedAndRetiredNamespaceRecovery": 15,
    "TestPremiumLongBacklog": 15,
    "TestRSSManagementConfirmationScope": 15,
    "TestRestartStaleStagingHold": 30,
    "TestScheduledVerificationRestartAndRestore": 15,
    "TestUnresolvedAcquisitionRequiresRestart": 25,
    "TestRestartResolvedApprovedDeletion": 15,
    "TestRestartResolvedEmptyAcquisition": 15,
    "TestRestartResolvedPreparedAcquisition": 15,
    "TestCompanionVersionRefresh": 25,
    "TestID3AdverseChapterGraphNative": 10,
    "TestNativeBacklogContinuesPastTransientFailure": 20,
    # Previously underestimated tests observed in native race qualification.
    "TestPrivateProtectedPromotionRecovery": 80,
    "TestReconciliationHistoricalProjectionAndCompanions": 65,
    "TestFeedPublisherReferencePrivacyLifecycle": 50,
    "TestRestoreForwardBaseline": 40,
    "TestCatalogueSnapshotOfflineRecovery": 40,
    "TestSmallCompanionFilePresentation": 35,
    "TestBoundMediaProfiles": 30,
    "TestTrustedNetworkRestoreReview": 30,
    "TestCatalogueSnapshotPruneFaults": 30,
    "TestRestoreProfileRemap": 30,
    "TestRSSCurrentCompanionPages": 30,
    "TestTrustedNetworkAlternateAndCorrection": 25,
    "TestHistoricalEpisodePublisherConflictAndLocalDamage": 25,
    "TestVisibleStorageNamespace": 25,
    "TestEncodedCompanionTranscriptsNative": 25,
    "TestDeploymentOverlayBackupRestore": 25,
    "TestCatalogueSnapshotRetention": 20,
    "TestConfinedVorbisCodebookNative": 20,
    "TestSimpleChaptersNative": 20,
    "TestRSSCachedCompanionBodyIntegrity": 20,
    "TestTrustedNetworkArchiveLifecycle": 20,
    "TestFeedRedirectPrivacyFailedRefresh": 20,
    "TestRestoreRemapRefusalAndInterruption": 20,
    "TestCatalogueSnapshotOfflineRecoveryFaults": 20,
    "TestConsequentialSettingsRejectStaleForms": 15,
    "TestBrowserRepairReplacement": 15,
    "TestCompanionVerificationAndRecovery": 15,
    "TestPublisherReconciliationContradictoryTurnover": 15,
    "TestPortableLogicalFormatAdmission": 15,
    "TestDirectDeletionConfirmation": 15,
    "TestNotificationProducerRecovery": 15,
}


def cost(test):
    return COST.get(test[1], 2)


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
    partition(inventory, SHARD_COUNT)
    manifest = directory / "manifest.json"
    manifest.write_text(json.dumps(dict(identity=identity, packages=packages), sort_keys=True) + "\n")
    digest = sha(manifest)
    print(f"Compiled {len(packages)} race packages, {len(inventory)} tests in {time.monotonic()-started:.1f}s; manifest {digest}", flush=True)
    if "GITHUB_OUTPUT" in os.environ:
        with open(os.environ["GITHUB_OUTPUT"], "a") as f:
            f.write(f"manifest={digest}\nproducer-attempt={identity['attempt']}\nmatrix={json.dumps(list(range(SHARD_COUNT)), separators=(',', ':'))}\n")
    return digest


def read_bundle(directory, expected, producer_attempt=None):
    root, identity = source_identity()
    if producer_attempt is not None:
        require(re.fullmatch(r"[1-9][0-9]*", producer_attempt) and identity["attempt"].isdecimal()
                and int(producer_attempt) <= int(identity["attempt"]), "invalid race producer attempt")
        # A failed-job retry may reuse this same run's verified successful
        # compiler output. Canonical release admission still requires a
        # coherent complete attempt, not a mixture of job attempts.
        identity = dict(identity, attempt=producer_attempt)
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
    if count <= len(ISOLATED):
        raise ValueError("insufficient general race shards")
    shards = [[] for _ in range(count)]
    loads = [0] * count
    remaining = set(tests)
    for i, (name, _) in enumerate(ISOLATED):
        matches = [test for test in remaining if test[1] == name]
        require(len(matches) == 1, "missing or ambiguous isolated race workload")
        shards[i].append(matches[0])
        remaining.remove(matches[0])
    for test in sorted(remaining, key=lambda test: (-cost(test), test)):
        i = min(range(len(ISOLATED), count), key=lambda i: (loads[i], i))
        shards[i].append(test)
        loads[i] += cost(test)
    shards = [sorted(shard) for shard in shards]
    combined = [test for shard in shards for test in shard]
    if not all(shards) or len(combined) != len(tests) or sorted(combined) != sorted(tests):
        raise ValueError("race shards do not exactly cover inventory")
    return shards


# These tests are deliberately exercised in separate actual qualification modes.
DEEP = {"TestRSSLargeAggregateProofProgress", "TestRSSLargeEpisodeHistory",
        "TestExplorerConcurrentRSSMaintenance",
        "TestCollisionScansBeyondHistoricalDirectoryLimit", "TestRSSCurrentCompanionPages",
        "TestArchiveInventoryBeyondHistoricalLimits", "TestDeletionBeyondHistoricalDirectoryLimit",
        "TestPublisherReconciliationAccumulatedHistory"}
SEPARATE = {
    "TestPublisherReconciliationAccumulatedHistory": "opt-in accumulated publisher history stress",
    "TestMediaReaderQualification": "requires disposable distinct-UID reader qualification",
    "TestCatalogueSnapshotMountQualification": "requires disposable mounted snapshot qualification",
    "TestRestoreRemapIdentityQualification": "requires disposable distinct-UID restore qualification",
    "TestCompanionActualFilesystemRepair": "requires an isolated ext4 or XFS test mount",
    "TestRSSLargeAggregateProofProgress": "opt-in 24 long episode stress",
    "TestRSSLargeEpisodeHistory": "enable large physical-file history stress explicitly",
    "TestCollisionScansBeyondHistoricalDirectoryLimit": "opt-in large physical directory stress",
    "TestDeletionBeyondHistoricalDirectoryLimit": "deep directory qualification",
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
              "TestProtectedOriginalAndCompanionBackupDeletion"}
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


def discover_ordinary():
    packages = list(json_stream(command("go", "list", "-json", "./...")))
    listing = [json.loads(line) for line in command("go", "test", "-json", "-list", ".", "-count=1", "./...").splitlines()]
    return ordinary_inventory(packages, listing)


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
            events.append(event)
            if event.get("Action") == "output":
                print(event["Output"], end="", flush=True)
        if process.wait():
            raise subprocess.CalledProcessError(process.returncode, cmd)
    require(all(e.get("Package") == package for e in events), "unexpected package in race output")
    require([e["Action"] for e in events if not e.get("Test") and e["Action"] in ("pass", "fail", "skip")] == ["pass"],
            "missing successful package result")
    check_events(events, names, allow_optional_media=True)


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
    parser.add_argument("--selector", choices=("deep", "filesystem"))
    args = parser.parse_args()
    if args.selector:
        print("^(" + "|".join(sorted(DEEP if args.selector == "deep" else FILESYSTEM)) + ")$")
        return
    if args.check_events:
        events = [json.loads(line) for line in args.check_events.read_text().splitlines()]
        if args.ordinary:
            require(not (args.deep or args.filesystem), "conflicting test accounting modes")
            check_ordinary_events(events, discover_ordinary())
        else:
            check_events(events, deep=args.deep, filesystem=args.filesystem)
        return
    if args.build_bundle:
        build_bundle(args.build_bundle)
        return
    if args.shard is None or args.count != SHARD_COUNT or not 0 <= args.shard < args.count or not args.bundle or not args.manifest_sha256:
        parser.error("a verified bundle and valid shard are required")
    packages = read_bundle(args.bundle, args.manifest_sha256, args.producer_attempt)
    inventory = [(p, name) for p, (_, _, names) in packages.items() for name in names]
    selected = partition(inventory, args.count)[args.shard]
    print(f"Race inventory: {len(inventory)} tests; shard {args.shard + 1}/{args.count}: "
          f"{len(selected)} tests; estimated cost {sum(map(cost, selected))}s", flush=True)
    chosen = defaultdict(list)
    for package, name in selected:
        print(f"{package} {name}", flush=True)
        chosen[package].append(name)
    if not args.plan:
        for package, names in chosen.items():
            binary, cwd, _ = packages[package]
            timeout = args.timeout
            if args.shard < len(ISOLATED):
                name, timeout = ISOLATED[args.shard]
                require(names == [name] and len(chosen) == 1,
                        "isolated race workload must execute alone")
            run_package(package, binary, cwd, names, timeout)


if __name__ == "__main__":
    main()
