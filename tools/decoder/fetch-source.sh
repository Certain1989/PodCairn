#!/bin/sh
# SPDX-License-Identifier: MIT
# Fetch the fixed upstream release. build.sh authenticates the exact bytes
# and release signature before unpacking or building anything.
set -eu
[ "$#" = 1 ] || exit 1
mkdir "$1"
cd "$1"
wget -q -T 60 -O ffmpeg-9.1.tar.xz https://ffmpeg.org/releases/ffmpeg-9.1.tar.xz
wget -q -T 60 -O ffmpeg-9.1.tar.xz.asc https://ffmpeg.org/releases/ffmpeg-9.1.tar.xz.asc
wget -q -T 60 -O ffmpeg-devel.asc https://ffmpeg.org/ffmpeg-devel.asc
