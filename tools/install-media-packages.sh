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
sudo apt-get "${options[@]}" -o APT::Update::Error-Mode=any update -qq
versions=()
for package in "${packages[@]}"; do
  candidate=$(apt-cache policy "$package" | awk '/Candidate:/ && !found {print $2; found=1}')
  [[ -n "$candidate" && "$candidate" != '(none)' ]]
  versions+=("$package=$candidate")
done
sudo apt-get "${options[@]}" install -y --no-install-recommends "${versions[@]}"
dpkg-query -W "${packages[@]}"
