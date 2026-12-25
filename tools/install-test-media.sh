#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Independent media tools for the ordinary test suite on a hosted runner.
# Builds only the pinned Apache-licensed libxaac test encoder: the Ubuntu
# fdkaac package lacks SBR/PS encoding. No runtime linkage, redistribution,
# registry access or workflow credentials. Prints the encoder directory.
set -euo pipefail
export LC_ALL=C
[[ $# == 1 && -d $1 ]]
bash "$(dirname "$0")/install-media-packages.sh" full >&2
xaac_commit=2fbadd57bca46693b7a077bcf1513131106d960c
xaac_tree=731b98d7336d5863e27f784eba03af29fa8669e4
xaac_src="$1/xaac-source"
xaac_build="$1/xaac-build"
git init -q "$xaac_src"
for attempt in 1 2 3; do
  if timeout 120s git -C "$xaac_src" fetch -q --depth=1 https://github.com/ittiam-systems/libxaac.git "$xaac_commit"; then break; fi
  [[ $attempt != 3 ]]
  sleep 5
done
git -C "$xaac_src" -c advice.detachedHead=false checkout -q --detach FETCH_HEAD
test "$(git -C "$xaac_src" rev-parse HEAD)" = "$xaac_commit"
test "$(git -C "$xaac_src" rev-parse HEAD^{tree})" = "$xaac_tree"
cmake -S "$xaac_src" -B "$xaac_build" -DCMAKE_BUILD_TYPE=Release -DBUILD64=ON >&2
cmake --build "$xaac_build" --target xaacenc --parallel 2 >&2
PATH="$xaac_build:$PATH"
ffmpeg -version >&2
ffprobe -version >&2
sha256sum "$(command -v ffmpeg)" "$(command -v ffprobe)" "$(command -v metaflac)" "$(command -v xaacenc)" "$(command -v iconv)" >&2
printf '%s\n' "$xaac_build"
