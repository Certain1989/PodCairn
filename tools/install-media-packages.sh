#!/usr/bin/env bash
# Independent test tools from the runner's signed Ubuntu package repositories.
set -euo pipefail
export LC_ALL=C
[[ $# == 1 ]]
case "$1" in
  full) packages=(ffmpeg flac libwavpack1) ;;
  deep) packages=(ffmpeg) ;;
  *) echo 'Unknown media qualification mode' >&2; exit 1 ;;
esac
# Retry transient transport failures; time out stalled connections. The workflow
# also bounds the complete provisioning step, including successful slow transfers.
options=(-o Acquire::Retries=2 -o Acquire::http::Timeout=60 -o Acquire::https::Timeout=60)
# Only the Ubuntu repositories. The runner lists others, whose failures are no
# reason to stop.
sudo apt-get "${options[@]}" -o Dir::Etc::sourcelist=/etc/apt/sources.list.d/ubuntu.sources -o Dir::Etc::sourceparts=- \
  -o APT::Update::Error-Mode=any update -qq
versions=()
for package in "${packages[@]}"; do
  candidate=$(apt-cache policy "$package" | awk '/Candidate:/ && !found {print $2; found=1}')
  [[ -n "$candidate" && "$candidate" != '(none)' ]]
  versions+=("$package=$candidate")
done
# Leave a very slow mirror connection and continue on a new one; packages that
# already arrived are kept. The installation itself is never interrupted.
for attempt in 1 2; do
  if sudo timeout 180s apt-get "${options[@]}" install -y --download-only --no-install-recommends "${versions[@]}"; then break; fi
done
sudo apt-get "${options[@]}" install -y --no-install-recommends "${versions[@]}"
dpkg-query -W "${packages[@]}"
