

## Prerequisites

- **Go 1.27.4** (the pinned development and CI toolchain)
- **[Task](https://taskfile.dev)** — task runner (`go install github.com/go-task/task/v3/cmd/task@latest`)

## Common Tasks

### After writing a new code

Confirm that linting and tests pass, using

```
task check
```


### Build and Run

To quickly start the local server for manual testing, use

```
task build run
```


## Build & Development Commands

Uses [Task](https://taskfile.dev) as the build system:

```bash
task check          # Run fmt + lint + test (full validation)
task test           # Run all tests (no cache)
task test:verbose   # Run tests with verbose output
task lint           # go vet + gofmt check
task fmt            # Format code
task build          # Build binary
task run            # Run locally (DATA_DIR=./temp/data, PORT=8080)
task docker:build   # Build Docker image
task docker:run     # Run Docker container locally
task clean          # Remove binary and temp data
```

Run a single test:
```bash
go test -run TestFunctionName ./pkg/podstash/
```


### Code Standards

- Run `task fmt` before committing — `gofmt` + `goimports`
- Run `task lint` to check for issues
- Follow the patterns in `conventions/go.md` (logging, error handling)
- Tests and linting must always pass, always fix issues that occur.
- Add new tests for new features


## Development Flow

### Commit Format

Use [Conventional Commits](https://www.conventionalcommits.org/):

```
feat: add --headless flag to start command
fix: prevent daemon from crashing on stale PID file
refactor: extract session validation into shared helper
```

Explain *why* in the commit message, not just *what*.

### Pull Requests
Ensure that the branch is up-to-date with `main` then open a Pull Request and include a clear description of the purpose of the change. Don't just list what changed, but explain why.

## Build and publication safety

Validation uses Go directly (formatting, vet, regression and race tests, and
static builds for Linux amd64 and arm64). Container smoke tests run locally
on the matching runner architecture with a read-only root filesystem and a
temporary synthetic data directory, without network access outside the
container. These builds do not log in to or publish to a package registry.

Automatic registry publishing on main and tags is disabled. Publication
requires a separate, explicitly approved release of the verified candidate;
a successful source check or merge is not a release.

Review dependency and vulnerability updates weekly, review Go, base image,
and upstream changes monthly, and address reachable security issues promptly.

The validation workflow uses a pinned Go vulnerability scanner against
source and both static binaries and a checksum-pinned image scanner
against the builder and local candidate image. Review findings and
the recorded software bills of materials before any release; successful
report generation alone does not mean the image has no vulnerabilities.

## Isolated dependency qualification

The synthetic probes under `tools/dependency-probe` run in a separate Go
module on native Linux amd64 and arm64. They do not link a database or
password-hashing implementation into Podstash. The initial probe resolution
uses the Go checksum database; resolved versions and hashes must be reviewed
and pinned before treating the probes as reproducible qualification.
All database paths and credentials in these tests are disposable fixtures.

## Candidate image artifacts

Validation creates one non-published OCI image archive for Linux amd64 and
arm64, with minimal BuildKit provenance. The inspection tool checks content
digests, both platform manifests, runtime file inventory, notices and
configuration before the archive is uploaded as a short-lived workflow
artifact. Both native smoke jobs download that same artifact, verify the
archive and index digests, load the corresponding image config/layers, and
run and scan it. A Docker image ID is a config digest, not an index digest.

The OCI archive contains public application source-derived binaries and
notices, not data, configuration from an installation, or credentials.
No registry login or package publication occurs in validation. Do not
publish a candidate merely because an artifact exists.
