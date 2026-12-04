# CLAUDE.md

## Project

PodCairn is a self-contained podcast archiver written in Go. It subscribes to RSS feeds, archives original episode bytes and associated publisher metadata on disk. Media remains in ordinary files, with a private embedded SQLite catalogue.

## Build & Development Commands

Follow the development workflow and guidelines in @DEVELOPMENT.md

## Design Principles

1. **Clean Architecture**
   - Clear separation of concerns
   - Package-level organization by domain
   - Explicit dependencies via interfaces

2. **Dependency Injection**
   - All dependencies injected via constructors
   - Use interfaces for external dependencies
   - No global state or singletons

3. **Testable Code**
   - Small, focused functions
   - Interfaces for mockable dependencies
   - Pure functions where possible
   - Test coverage for all new code

4. **Minimal Dependencies**
   - Prefer the standard library when possible and add new local packages for utilities.
   - But we reasonable and add new dependencies when appropriate, for example:
     - use well known and validate security, auth, or encryption libraries instead of writing new packages.
     - use well known and tested libraries that implement large standards like interacting with MP3 tags, PDFs, Websockets, etc.
   - Be picky about adding new dependencies, check the quality and consider vendoring them if they are small complete and focused packages.

Follow the Go conventions in @conventions/go.md

## Architecture

Single Go package (`pkg/podcairn/`) with a thin `main.go` entry point.

**Core flow:** `main.go` → explicit `init-archive` for empty mounts, then
`Run(cfg)` opens the existing bound catalogue, reconciles intents, and starts
the scheduler and optional authenticated management. There is no old-format
import or automatic reinitialization of missing state.

**Key files:**
- `archive_roots.go`, `archive_config.go` — separate mounted roots, locks, configuration and archive binding
- `catalogue.go`, `catalogue_v19.sql`, `catalogue_upgrade.go` — canonical SQLite schema, checked transactions and forward-transition mechanism
- `feed_catalogue.go`, `runtime.go` — accepted feed snapshots, stable identities, scheduler and source generations
- `acquisition.go`, `ingest.go` — durable acquisition, no-replace publication and restart recovery
- `backup_v2.go`, `logical_export.go`, `inventory.go` — coordinated native backup/restore
- `server.go`, `handlers.go`, `management_catalogue.go`, `local.go` — protected management and headless commands
- `outbound.go`, `budget.go`, `tags.go`, `privacy.go` — checked transport, limits and metadata handling

**Data layout:** see README.md for `/config` and `/media`, including the private
catalogue and media-side staging subtree. Never overwrite existing archive
bytes or adopt unknown files. Keep the archive consumer mount read-only and
independently mask private staging. Transactions must not span network or
media work. Preserve bounded admission and short publication exclusion.

**Testing:** Table-driven tests, `t.TempDir()` for isolation, `HTTPClient`
interface for mocking HTTP, synthetic fixtures only. Validate the full
regression suite and race detector; container smoke uses separate mounts.

## Configuration

See README.md for explicit initialization, persisted configuration, management
security and supported environment settings. No `DATA_DIR` compatibility
mode. Missing or inconsistent catalogue state must fail closed.

## Dependencies

Use the locked Go modules and pinned Go 1.27.4 development/CI toolchain.
Embedded SQLite, password hashing, ID3v2 tags, and filesystem/name checks use
qualified dependencies. Prefer the standard library for new work.
