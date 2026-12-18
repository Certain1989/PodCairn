#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# The recipient's rebuilt decoder, linked against the modified glibc, must
# actually decode under the same confined contract; it is never shipped.
set -euo pipefail
umask 077
export LC_ALL=C
[[ $# == 1 && $1 == /* && -d $1 ]]
exported=$1
cd "$(dirname "${BASH_SOURCE[0]}")/../.."
work=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/podcairn-recipient-tests.XXXXXXXX")
trap 'rm -rf -- "$work"' EXIT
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
