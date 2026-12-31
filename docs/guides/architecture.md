# Architecture and design decisions

[Project overview](../../README.md) · [Development](../../DEVELOPMENT.md) · [Operator guide](../operator-guide.md)

This describes the 2.0.0 beta architecture, not the published v1.0.0 implementation or a release qualification. The beta storage baseline is incompatible with that release. See the [release index](../releases/README.md) and the beta warning in the project overview before operating an archive. These decisions explain the present design and its constraints; they are not a promise that the implementation will never change.

## At a glance

```text
Original RSS and publisher resources
        | checked acquisition, native scheduler
        v
Private catalogue <--> durable intents --> private staging
        |                                     | qualification
        |                                     v
        |                              owned original files
        |                                     |
        +--> integrity and disclosure evidence+
        |                                     |
        +--> management / Problems            +--> authenticated RSS and resources
        +--> backup / restore                 +--> optional read-only file consumer
        +--> optional notification worker
```

The writer owns the archive. Consumers do not schedule downloads or change its identity records. A notification receiver, directory provider or player can be absent without becoming a required part of the archive writer.

## 1. Preserve podcasts rather than build another player

**Context.** Publishers can change or withdraw episodes. A playback application's catalogue or current upstream feed is not necessarily a record of what was previously acquired.

**Decision and rationale.** PodCairn independently polls original RSS, acquires and retains qualified original material, and offers optional authenticated RSS to existing podcast clients. It has no playback engine, listening history, progress synchronization or recommendations. The scheduler and database are embedded in the application. Explicit, on-demand public directory search helps an administrator locate original RSS for a new subscription; it does not supply episode history or become an ongoing dependency. Direct feed URLs and OPML remain useful without directory access.

**Consequences.** A client must implement the desired listening features and compatible authentication. PodCairn cannot recover an episode it never obtained if neither the publisher nor a verified backup has it. New required infrastructure should have a compelling preservation benefit.

See [runtime](../../pkg/podcairn/runtime.go), [scheduler](../../pkg/podcairn/scheduler.go) and [directory lookup](../../pkg/podcairn/directory_lookup.go).

## 2. Ordinary files and a single authoritative catalogue

**Context.** Media should remain independently usable, but filenames alone cannot reconstruct publisher identity, provenance, resource associations or interrupted operations.

**Decision and rationale.** Store media in human-readable owned paths; keep indexed stable local identifiers, scoped constraints, evidence and durable operation intents in embedded SQLite. Keep deployment settings distinct from catalogue state and transient caches, sessions and work progress. This avoids a separate database service, ORM or global content-addressed store as default infrastructure, and avoids maintaining competing copies of authoritative metadata. SQLite transactions protect catalogue changes; filesystem changes require their own checked publication and recovery protocol.

The separate config and media roots are bound to an archive identity and held under exclusive writer locks. Use configurable non-root ownership and the private or shared-read-only permission profile. Visible reserved directories contain staging, recovery and protected originals; visibility is not access permission. A direct filesystem consumer must receive only a qualified read-only mount with the private subtree independently masked. The config root is never a consumer mount.

**Consequences.** Storage must satisfy the documented filesystem, permission and capacity requirements. Initialization is explicit and restricted to qualified empty roots. Missing roots, foreign occupants or uncertain ownership must not trigger automatic recreation, adoption or recursive permission repair. Bounded queries and transactions, indexed scopes and stable allocated paths matter more than convenient whole-catalogue scans. Do not hold a catalogue transaction open across a network request or long media operation. Both roots need backups.

See [storage](storage.md), [root binding](../../pkg/podcairn/archive_roots.go), [permissions](../../pkg/podcairn/permissions.go) and [schema](../../pkg/podcairn/catalogue_v36.sql) with its additions in [37](../../pkg/podcairn/catalogue_v37.sql), [38](../../pkg/podcairn/catalogue_v38.sql), [39](../../pkg/podcairn/catalogue_v39.sql) and [40](../../pkg/podcairn/catalogue_v40.sql).

### State and configuration boundaries

| Responsibility | Authority |
| --- | --- |
| Bootstrap and service identity | Explicit deployment inputs: roots, numeric identity, listeners, authentication and proxy/TLS configuration. |
| Machine-local preferences | Independently versioned, archive-bound `settings.sqlite` (format 3): saved nonsecret schedules, logging, optional directory access, resource budgets, scheduled-verification limits and disk reserves. |
| Archive state and policy | Canonical catalogue (schema 40): retained evidence, identities, durable intents, subscriptions, backup policy, notifications, network rules and distribution grants. |
| Retained objects | Owned ordinary files under the media root, including protected originals and associated material. |
| Transient state | In-memory sessions, queues, caches and work progress; not an alternative source of durable archive truth. |

The catalogue uses typed SQLite tables, scoped constraints and indexed identities. Keep durable facts and policy in their responsible store rather than duplicating them in sidecar files or caches. The local settings store is a typed singleton, not a general key-value store. Its archive binding and schema are checked before catalogue recovery. Built-in defaults are overlaid by explicitly saved preferences, then explicit environment overrides. Overrides are never written back; the effective configuration is fixed for the running writer, with validated pending changes applied on restart. Revision-checked edits prevent stale settings forms from silently replacing newer values. Authentication and mount authority remain outside browser-editable preferences.

Full backups preserve source local settings as independently versioned evidence. Ordinary restore creates destination defaults; catalogue-only recovery retains the independently bound current settings store, or takes the backup's copy when the config directory is empty. Machine-local capacity is therefore not silently changed by restoring an older archive catalogue. See [deployment configuration](installation.md#deployment-configuration), [local preferences](../../pkg/podcairn/local_preferences.go) and [settings store](../../pkg/podcairn/settings_store.go).

## 3. Acquire original material and qualify before exposure

**Context.** A successful HTTP transfer or recognizable media header does not establish a complete, safe or usable episode.

**Decision and rationale.** Acquisition uses bounded native scheduling, checked transport and disk admission. Durable intents and checked no-replace publication bridge catalogue and filesystem changes. Retain qualified original audio bytes, including embedded tags and artwork, and preserve supported associated publisher material such as notes, chapter documents, images and transcripts, with their provenance. Preserve protected originals separately when appropriate; a safe derivative of artwork is not a replacement audio file.

Format-aware structural, completeness and disclosure checks complement full audio decoding using a standalone, bounded, OS-confined FFmpeg CLI. Decoding can detect invalid audio beyond an apparently valid prefix, but cannot prove identity, transport completeness, safe metadata or ownership. The decoder is a validation subprocess, not a playback or transcoding service; there is no host decoder fallback or external decoder interface. Consumer reads do not invoke it.

**Consequences.** Qualification costs CPU, temporary storage and time, and some material cannot be exposed. A format extension must preserve the separate checks, resource bounds and original-byte guarantees. The MIT application and separately invoked LGPL-compatible decoder have distinct distribution obligations: preserve the configured build restrictions, notices, exact corresponding source, SBOM and source-first publication checks. Do not substitute an arbitrary FFmpeg build.

See [acquisition](../../pkg/podcairn/acquisition.go), [ingest](../../pkg/podcairn/ingest.go), [qualification](../../pkg/podcairn/media_qualification.go), [decoder invocation](../../pkg/podcairn/decoder_cli.go) and [decoder build](../../tools/decoder/README.md).

## 4. Local identity outlives mutable publisher identity

**Context.** GUIDs, enclosure locators, dates and publisher metadata may change independently. Equal bytes do not necessarily mean equal episodes; a changed locator does not necessarily mean a new episode.

**Decision and rationale.** Separate stable local episode IDs, paths and local RSS identity from changing upstream observations. Preserve first and acquired evidence and retain historical associations after withdrawal. Accept corroborated observations; contradictory or suspicious identity candidates must not silently merge or authorize duplicate acquisition. Explicit scoped bulk reconciliation presents corroborated proposals for administrator review and revision-checked confirmation; uncertain proposals remain unresolved. Source rotation is not a new archive by default.

**Consequences.** Defer affected work rather than treating an entire archive as unusable. Independently eligible historical material and local verification remain available. Distinguish a changed upstream description from damaged local bytes, and identity corroboration from digest equality. Withdrawn material is not evidence that the publisher can still supply it. Preserve indexed, bounded traversal and complete eligible exports rather than inventing a fixed archive-size ceiling. Large histories still have real time, space and admission costs; an incomplete response must not be reported as complete.

See [feed changes and source rotation](ingestion.md#publisher-feed-changes-and-source-rotation), [publisher identity](../../pkg/podcairn/publisher_identity.go), [reconciliation](../../pkg/podcairn/publisher_reconciliation.go) and [management confirmation](../../pkg/podcairn/reconciliation_management.go).

## 5. Separate preservation, disclosure and authority

**Context.** A private archive can retain publisher information that should not be sent to a client. Management authority, upstream credentials and consumer access serve different purposes.

**Decision and rationale.** Generate authenticated local RSS from eligible retained evidence, preserving supported publisher semantics rather than replaying raw XML. Serve qualified local enclosures and associated resources with independent authorization. Unavailable, unsafe or unqualified material is omitted; do not invent substitutes or fetch upstream during ordinary delivery. Private originals and source locators are not automatically distributable. Redaction reduces risk but cannot identify every possible secret in arbitrary publisher material.

Management supports Basic, trusted external identity and native OIDC, or headless operation without a web listener. Consumer RSS supports per-archive Basic credentials and scoped private access URLs with rotation and revocation; management OIDC is not consumer OIDC. Stable local resource identities are distinct from their access credentials.

Checked outbound transport validates TLS, DNS/address policy and redirects; it does not forward credentials indiscriminately between origins. Explicitly reviewed trusted-private HTTPS address/host/port exceptions are narrow network authority, not a general LAN-trust switch or TLS bypass. Directory requests remain public-only. Restored authority requires review where documented.

**Consequences.** Consumer and management authentication, resource disclosure and network admission must remain independent. Avoid logging private locators, access URLs or raw metadata. Even correct RSS semantics do not guarantee interoperability with every client; test the actual feed and resource authentication.

See [authentication and network policy](authentication.md), [private RSS](private-rss.md), [outbound transport](../../pkg/podcairn/outbound.go), [RSS](../../pkg/podcairn/rss.go) and [credentials](../../pkg/podcairn/rss_credentials.go).

## 6. Recover conservatively and version backups separately

**Context.** The publisher is not a backup. A crash, filesystem fault or stale catalogue can leave ambiguous evidence, and destructive cleanup can make it worse.

**Decision and rationale.** Verification is non-destructive; repair is explicitly scoped and confirmed, distinguishing exact restoration from nonidentical replacement. Preserve established paths, identity and provenance through interrupted operations. Retiring a subscription preserves its archive; permanent deletion is a separate confirmed operation. Never evict retained media to recover space. Durable recovery records and checks prevent uncertain ownership from becoming permission to overwrite or delete. The check of a file has three outcomes: its content is good, it is refused, or nobody could look at it. A failed read, a fault in the program or a timeout is always the third one, which says nothing about the file: it ends no earlier result and is not remembered.

Maintain a canonical development schema and explicit forward transition machinery from a supported baseline, with refusal of incompatible earlier formats rather than automatic conversion or downgrade. Full stopped-writer backups preserve both roots with physical and independently versioned portable logical representations. Optional scheduled catalogue-only snapshots use a separate private backup location and are not copies of media. Restore checks identity, inventory and permissions; changing service UID/GID or permission profile requires explicit remapping. External deployment secrets must be retained separately. Catalogue-only recovery needs independent roots and conservative reconciliation, not blind replacement of a newer catalogue.

Catalogue schema 40 and local settings format 3 are distinct from the full backup bundle (4), portable logical representation (1) and catalogue snapshot format (3). Version the representations independently; an application schema change need not redefine the portable backup encoding. Schema 39 is upgraded at startup after a verified copy of the old catalogue; earlier archive formats are refused.

**Consequences.** Recovery can require an administrator, additional disk space and a verified backup. No automatic reset or conversion is implied by a new schema. Snapshot retention concerns owned successful snapshots, not archive retention. A SQLite database and its rollback journal must be preserved as one recovery unit; native recovery of correctly paired files is distinct from manually combining files from different copies or points in time. Archive binding and integrity checks cannot guarantee detection of every mismatched generation. Such recombination is unsupported. Use the documented backup and restore procedures; test recovery, including failure and interruption, rather than assuming a copied database is a complete recovery plan.

See [recovery](recovery.md), [backup and restore](backup-and-restore.md), [catalogue upgrades](../../pkg/podcairn/catalogue_upgrade.go), [full backup](../../pkg/podcairn/backup_v2.go) and [snapshot restore](../../pkg/podcairn/catalogue_snapshot_restore.go).

## 7. Make operation observable without making alerts a dependency

**Context.** Successful polling is not evidence of complete acquisition; a healthy process is not proof of intact media. Persistent impairment and integrity faults need attention without a stream of routine successes.

**Decision and rationale.** Use native scheduling, bounded health observations, explicit capacity and reserve accounting, and the management Problems view. Optional administrator notifications use one saved HTTPS destination: Gotify, ntfy or a generic JSON webhook. A separate native worker and standard-library transport observe recorded incidents, group and deduplicate them durably, and support opening, escalation and recovery rather than sending each failed attempt. Sustained transient impairment and actionable faults are distinguished. Retry is bounded; test notification status is separate from operational delivery.

**Consequences.** A failed receiver must not become an archive dependency. An ambiguous acknowledgement can lead to repeated delivery with the same event ID; this is not exactly-once delivery or proof of phone receipt. Restoring a backup disables delivery and clears its credential pending destination review. Sensitive titles are excluded by default. External liveness, storage and backup monitoring remain necessary, particularly if the writer cannot run or record evidence.

See [administrator notifications](../operator-guide.md#administrator-notifications), [incident state](../../pkg/podcairn/notification_incidents.go), [worker](../../pkg/podcairn/notification_worker.go) and [transport](../../pkg/podcairn/notification_transport.go).

## 8. Keep the management and maintenance stack small

**Context.** Archive administration is intermittent; it should not need a separate frontend build or a large application platform.

**Decision and rationale.** Use server-rendered Go HTML with local Oat assets and limited progressive enhancement. Persistent Light, Dark and System preferences, ordinary forms usable without JavaScript, accessible controls and themed refusal/return navigation support administration without a SPA. Consequential actions require explicit confirmation; expired or stale previews must not be executed automatically.

Prefer focused Go code, small interfaces, the standard library where appropriate, pinned and verifiable build inputs, synthetic regression cases and independently meaningful negative tests. The maintenance and decoder guides describe the native build, qualification and source-first distribution process. Documentation-only validation is distinct from application or release qualification.

**Consequences.** New abstractions or dependencies need a clear maintainability or correctness benefit. Preserve keyboard access, bounded management views and safety confirmations; test behavior, not just appearance. Do not treat successful local tests or CI as universal client compatibility or proof of deployment readiness.

See [templates](../../pkg/podcairn/templates/), [theme](../../pkg/podcairn/theme.go), [refusals](../../pkg/podcairn/management_refusal.go), [contributor conventions](../../AGENTS.md) and [maintenance](../maintenance.md).

## 9. Bound work rather than impose an archive-size quota

**Context.** Publishers can expose large histories and deployments differ substantially in memory, CPU, network and storage capacity. A fixed per-deployment workload is not an appropriate measure of what has already been archived.

**Decision and rationale.** Separate supported-format and security ceilings from configurable deployment capacity. Validate the resource vector together before runtime admission: feed input and concurrent parsing, per-object input, acquisition turns and poll slices, queues, RSS requests and streams, background proofs, cache sizes and management requests. Reserve capacity for useful work beyond feed refresh and for short requests alongside long streams. Account for disk reservations by underlying device against actual available space and the independent free-space reserve policy; live reservations are not a second durable archive record. A smaller incoming-object budget can defer new acquisitions; it does not invalidate already qualified originals or redefine the limits used by verification, repair and restore.

Use indexed, bounded catalogue traversal, bounded work batches, resumable native scheduling and evictable derived evidence. An administration page may paginate a history; RSS delivery must not quietly truncate eligible history to match a cache or page limit. Resource profiles are starting points, not hardware guarantees. Limits and concurrency must be measured against the actual deployment, and overloaded requests or deferred work must be reported honestly rather than treated as success.

**Consequences.** Larger limits can consume more memory, CPU, temporary space and I/O; cache eviction can require evidence to be recomputed. Configuration cannot waive transport, decoder, parser, authentication or disclosure safeguards. No external scheduler, database server or shared cache is needed. See [deployment resource budgets](installation.md#deployment-resource-budgets), [resource validation](../../pkg/podcairn/resource_budgets.go) and [budget accounting](../../pkg/podcairn/budget.go).

## Component map

The thin [main entry point](../../main.go) invokes the Go application package. The following links are starting points, not a complete file inventory.

| Responsibility | Entry points |
| --- | --- |
| Runtime and native work | [runtime](../../pkg/podcairn/runtime.go), [scheduler](../../pkg/podcairn/scheduler.go), [budget](../../pkg/podcairn/budget.go) |
| Roots, configuration and catalogue | [archive config](../../pkg/podcairn/archive_config.go), [catalogue](../../pkg/podcairn/catalogue.go), [schema](../../pkg/podcairn/catalogue_v36.sql) and its [additions](../../pkg/podcairn/catalogue_v37.sql), [upgrades](../../pkg/podcairn/catalogue_upgrade.go) |
| Local preferences and resource admission | [preferences](../../pkg/podcairn/local_preferences.go), [settings store](../../pkg/podcairn/settings_store.go), [settings recovery](../../pkg/podcairn/settings_recovery.go), [resource budgets](../../pkg/podcairn/resource_budgets.go) |
| Publisher evidence and acquisition | [feed catalogue](../../pkg/podcairn/feed_catalogue.go), [acquisition](../../pkg/podcairn/acquisition.go), [publisher reconciliation](../../pkg/podcairn/publisher_reconciliation.go) |
| Network and media boundaries | [trusted network](../../pkg/podcairn/trusted_network.go), [media qualification](../../pkg/podcairn/media_qualification.go), [decoder](../../pkg/podcairn/decoder_cli.go) |
| Delivery and management | [server](../../pkg/podcairn/server.go), [RSS assembly](../../pkg/podcairn/rss_assembly.go), [local delivery](../../pkg/podcairn/local.go), [templates](../../pkg/podcairn/templates/) |
| File check results for private RSS | [results](../../pkg/podcairn/delivery_checks.go), [storing them](../../pkg/podcairn/result_store.go), [change observation](../../pkg/podcairn/rss_changes.go), [preparation](../../pkg/podcairn/feed_preparation.go) |
| Integrity and recovery | [verification](../../pkg/podcairn/verification.go), [journal recovery](../../pkg/podcairn/journal_recovery.go), [logical export](../../pkg/podcairn/logical_export.go), [snapshots](../../pkg/podcairn/catalogue_snapshot.go) |
| Operations and notifications | [operational status](../../pkg/podcairn/operational_status.go), [Problems](../../pkg/podcairn/problem_overview.go), [notification configuration](../../pkg/podcairn/notification_config.go), [worker](../../pkg/podcairn/notification_worker.go), [program faults](../../pkg/podcairn/faults.go) |

## Before proposing a change

- Identify the authoritative state, ownership and failure/restart behavior; preserve original bytes, stable identities and established paths.
- Check bounds, authorization, privacy, negative cases and concurrent operations. Use synthetic reproductions; never publish real subscriptions, credentials or archive data.
- Discuss changes to required infrastructure, archive or disclosure guarantees, identity, security, migration or dependency/licence boundaries before implementing a new design.
- Add focused regression evidence and follow [development](../../DEVELOPMENT.md) and [maintenance](../maintenance.md) guidance. Explain the trade-off rather than treating the existing design as immutable.
