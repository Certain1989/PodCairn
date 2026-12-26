# PodCairn contributor conventions

PodCairn is an autonomous original-first podcast archive, not a player.
Use [Development](DEVELOPMENT.md) for commands, [the operator guide](docs/operator-guide.md)
for the supported interface and [Maintenance](docs/maintenance.md) for qualification.
The pinned Go toolchain is 1.27.5; the module targets Go 1.27.

## Engineering

- Prefer straightforward, idiomatic Go, small focused functions and the standard
  library. Use modern standard helpers (`slices`, `maps`, `strings.Cut`, `min`,
  `max`, `errors.Is`/`AsType`) where clearer. Preserve JSON presence, zero-value
  and wire semantics; do not mechanically modernize working code.
- Keep dependencies explicit, interfaces small and purposeful, and shared state
  bounded. Pass contexts through blocking operations; cancel and join workers.
- Check errors, wrap with `%w` when safe, use domain-specific typed errors or
  sentinels, and preserve cleanup failures. Do not ignore ambiguous commits,
  filesystem results or incomplete queries. Never include secret-bearing
  publisher locators or raw private metadata in errors or logs.
- Use structured `log/slog` with appropriate levels and safe context. Report
  actionable CLI errors without exposing credentials. Do not log and continue
  after a failure that invalidates a durable operation.
- Use table-driven tests, `t.TempDir()`, `t.Context()` and targeted injected
  dependencies; benchmark actual access paths where useful. Synthetic data only.
  Run formatting, vet and relevant regression tests; full CI remains separate.
- List every application test that needs the qualified native decoder in
  `tools/decoder-tests.txt`; all other tests must pass without a decoder. Keep
  `go.mod` and `go.sum` tidy.

## Architecture and invariants

See [Architecture and design decisions](docs/guides/architecture.md) for the
rationale, component map and contributor checklist.

The thin `main.go` entry point calls the `pkg/podcairn` package. Explicit empty-root
initialization precedes normal operation; existing archives are never reset.

- `archive_roots.go`, `archive_config.go`, `permissions.go`: separate roots,
  bound ownership, exclusive locks and checked deployment settings.
- `catalogue.go`, `catalogue_v36.sql`, `catalogue_v37.sql`, `catalogue_v38.sql`, `catalogue_v39.sql`, `catalogue_v40.sql`, `catalogue_upgrade.go`:
  one canonical SQLite catalogue, checked transactions and forward transitions.
  Released schema files are frozen; a change adds a new version.
- `feed_catalogue.go`, `runtime.go`, `scheduler.go`, `acquisition.go`, `ingest.go`:
  accepted observations, durable acquisition and no-replace publication.
- `outbound.go`, `trusted_network.go`, `budget.go`, `media_qualification.go`:
  checked transport, bounded admission and independent media qualification.
- `backup_v2.go`, `logical_export.go`, `catalogue_snapshot.go`: full backup,
  portable logical records and separate catalogue-only snapshots.
- `server.go`, `management_catalogue.go`, `local.go`, `rss.go`: protected
  management and separately authorized archive delivery.

Never overwrite archive bytes, adopt unknown files, rename existing owned paths
or hold catalogue transactions across network or long media operations. Keep
private material separately protected and direct consumer mounts read-only and
independently masked. Missing or inconsistent state must fail closed; the
current baseline has no pre-baseline conversion or `DATA_DIR` fallback.
Use the locked module graph and exact native decoder/source qualification; no
host decoder fallback, transcoding, playback state or external scheduler.
