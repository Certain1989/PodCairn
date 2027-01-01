#!/usr/bin/env bash
# Use the runner's signed Ubuntu package repositories, not a floating binary URL.
set -euo pipefail
fail(){ printf '%s\n' "$*" >&2; exit 1; }
if [[ $(dpkg-query -W -f='${db:Status-Status}' skopeo 2>/dev/null || true) != installed ]]; then
    # Only the Ubuntu repositories, not the others that the runner lists.
    sudo apt-get -o Dir::Etc::sourcelist=/etc/apt/sources.list.d/ubuntu.sources -o Dir::Etc::sourceparts=- \
        -o APT::Update::Error-Mode=any update -qq
    candidate=$(apt-cache policy skopeo | awk '/Candidate:/ && !found {print $2; found=1}')
    [[ -n $candidate && $candidate != '(none)' ]] || fail 'No signed Skopeo package candidate'
    sudo apt-get install -y --no-install-recommends "skopeo=$candidate"
    [[ $(dpkg-query -W -f='${Version}' skopeo) == "$candidate" ]] || fail 'Skopeo package version mismatch'
fi
[[ $(command -v skopeo) == /usr/bin/skopeo ]] || fail 'Skopeo executable is not the distribution package'
[[ -z $(dpkg -V skopeo) ]] || fail 'Installed Skopeo package verification failed'
dpkg-query -W skopeo
source "$(dirname "${BASH_SOURCE[0]}")/oci-transport.sh"
require_skopeo
