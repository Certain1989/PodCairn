#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Exercise the exact decoder bytes inside the supplied restricted image and
# through the independent media matrix and application lifecycle tests.
set -euo pipefail
umask 077
export LC_ALL=C
[[ $# == 2 && $1 =~ ^sha256:[a-f0-9]{64}$ && $2 == /* && -d $2 ]]
expected=$1
exported=$2
case "$(uname -m)" in x86_64) arch=amd64;; aarch64) arch=arm64;; *) exit 1;; esac
cd "$(dirname "${BASH_SOURCE[0]}")/../.."
work=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/podcairn-decoder-tests.XXXXXXXX")
trap 'rm -rf -- "$work"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
opts=(--rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges)
install -m 0555 "$exported/sandbox-test" "$work/canary"
install -m 0555 "$exported/descriptor-test" "$work/descriptor"
fixture="$work/fixture"
install -m 0444 pkg/podcairn/testdata/episode.mp3 "$fixture"
mounts=(--mount "type=bind,src=$fixture,dst=/fixture,readonly")
docker run "${opts[@]}" "${mounts[@]}" --mount "type=bind,src=$work/canary,dst=/native-test,readonly" --entrypoint /native-test "$expected" /fixture
# Actual confined CLI, same byte sequence as the verified native export.
decode() {
    docker run "${opts[@]}" "${mounts[@]}" --mount "type=bind,src=$work/descriptor,dst=/native-test,readonly" --entrypoint /native-test "$expected"
}
# Test all checked-in positive audio fixtures; generate the negative AAC cases
# from the independently generated tracked AAC fixtures using the independent host tool.
python3 -B tools/decoder/container-fixtures.py "$work/fixtures"
for path in "$work/fixtures"/positive/*; do
    install -m 0444 "$path" "$fixture"
    before=$(sha256sum "$fixture")
    decode
    [[ "$(sha256sum "$fixture")" == "$before" ]]
done
for path in "$work/fixtures"/negative/*; do
    install -m 0444 "$path" "$fixture"
    before=$(sha256sum "$fixture")
    status=0
    decode || status=$?
    # Distinguish an actual parser/decoder rejection from container invocation
    # failure, sandbox setup refusal, missing executable or a killed child.
    [[ "$status" == 183 || "$status" == 234 || "$status" == 1 ]]
    [[ "$(sha256sum "$fixture")" == "$before" ]]
done
printf 'Native %s runtime descriptor and confinement qualification passed\n' "$arch"
# Independent host media matrix and actual static Go acquisition/repair tests
# exercise the very same native decoder bytes; no test-only path in production.
python3 -B tools/decoder/test-decoder.py "$exported/podcairn-ffmpeg" pkg/podcairn/testdata/media
PODCAIRN_TEST_DECODER="$exported/podcairn-ffmpeg" PODCAIRN_REQUIRE_MEDIA_TOOLS=1 CGO_ENABLED=0 GOPROXY=off \
    go test -count=1 -timeout=180s -run '^(TestConfinedDecoder.*|TestConfinedVorbisCodebookNative|TestDecoderAdmissionAndMissingExecutable|TestVariablePacketPublicationVariants)$' ./pkg/podcairn
# Require the populated catalogue, native audio ingest, private RSS and
# restoration lifecycle on each architecture, not just decoder admission.
PODCAIRN_TEST_DECODER="$exported/podcairn-ffmpeg" PODCAIRN_REQUIRE_MEDIA_TOOLS=1 CGO_ENABLED=0 GOPROXY=off \
    go test -json -count=1 -timeout=90s -run '^(TestRSSSemanticFixtureDelivery|TestRestoreForwardBaseline)$' ./pkg/podcairn | tee "$work/lifecycle-tests.jsonl"
python3 -B - "$work/lifecycle-tests.jsonl" <<'PYTEST'
import json
from pathlib import Path
import runpy
import sys
check = runpy.run_path("tools/race-shard.py")["check_events"]
check((json.loads(line) for line in Path(sys.argv[1]).read_text().splitlines()),
      expected=["TestRSSSemanticFixtureDelivery", "TestRestoreForwardBaseline"])
PYTEST
# The recipient's rebuilt decoder, linked against the modified glibc, must
# actually decode under the same confined contract; it is never shipped.
recipient="$exported/relink/podcairn-ffmpeg"
[[ -f $recipient && ! -L $recipient ]]
grep -qa podcairn_recipient_libc_rebuild_v1 "$recipient"
python3 -B tools/decoder/test-decoder.py "$recipient" pkg/podcairn/testdata/media
PODCAIRN_TEST_DECODER="$recipient" PODCAIRN_REQUIRE_MEDIA_TOOLS=1 CGO_ENABLED=0 GOPROXY=off \
    go test -json -count=1 -timeout=180s -run '^(TestConfinedDecoder.*|TestDecoderAdmissionAndMissingExecutable)$' ./pkg/podcairn \
    | tee "$work/recipient-tests.jsonl"
python3 -B - "$work/recipient-tests.jsonl" <<'PYTEST'
import json
from pathlib import Path
events = [json.loads(line) for line in Path(__import__("sys").argv[1]).read_text().splitlines()]
passed = {e["Test"] for e in events if e.get("Action") == "pass" and e.get("Test") and "/" not in e["Test"]}
failed = [e for e in events if e.get("Action") == "fail"]
assert not failed and "TestDecoderAdmissionAndMissingExecutable" in passed and \
    sum(name.startswith("TestConfinedDecoder") for name in passed) >= 3, "recipient decoder tests incomplete"
print(f"recipient-decoder-decode: {len(passed)} confined decoder tests passed")
PYTEST
printf 'recipient-decoder-qualified: %s\n' "$(sha256sum "$recipient" | cut -d' ' -f1)"
