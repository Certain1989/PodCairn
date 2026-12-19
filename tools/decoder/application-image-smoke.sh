#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Run the shared native canary and full fixture matrix in an assembled app image.
set -euo pipefail
[[ $# == 2 && -d $2/positive && -d $2/negative ]]
image=$1
fixtures=$2
tmp=$(mktemp -d "${TMPDIR:-/tmp}/podcairn-image-smoke.XXXXXXXX")
trap 'rm -rf -- "$tmp"' EXIT
cc -static -pthread -O2 -Wall -Wextra -o "$tmp/sandbox-test" "$(dirname "$0")/sandbox-test.c"
cc -static -O2 -Wall -Wextra -o "$tmp/descriptor-test" "$(dirname "$0")/descriptor-test.c"
chmod 0555 "$tmp/sandbox-test" "$tmp/descriptor-test"
run_fixture() {
  local fixture=$1 harness=$2 expected=$3 before status=0 after
  before=$(sha256sum "$fixture")
  docker run --rm --pull never --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
    --mount "type=bind,src=$fixture,dst=/fixture,readonly" \
    --mount "type=bind,src=$harness,dst=/native-test,readonly" \
    --entrypoint /native-test "$image" /fixture || status=$?
  after=$(sha256sum "$fixture")
  if [[ $after != "$before" ]]; then
    echo "container modified fixture: $(basename "$fixture")" >&2
    return 125
  fi
  if [[ $expected == reject ]]; then
    [[ $status == 183 || $status == 234 || $status == 1 ]]
  else
    [[ $status == 0 ]]
  fi
}
run_fixture "$fixtures/positive/episode.mp3" "$tmp/sandbox-test" accept
for fixture in "$fixtures"/positive/*; do
  run_fixture "$fixture" "$tmp/descriptor-test" accept
done
for fixture in "$fixtures"/negative/*; do
  run_fixture "$fixture" "$tmp/descriptor-test" reject
done
