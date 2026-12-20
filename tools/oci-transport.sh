# Shared by read-only verification and protected Actions publication.
MIN_SKOPEO_VERSION=1.13.3

require_skopeo() {
    local version major minor patch floor_major floor_minor floor_patch
    version=$(skopeo --version)
    # Ubuntu ships development snapshots as X.Y.Z-dev; install-skopeo.sh pins
    # and verifies the exact distribution package before this check.
    [[ $version =~ ^skopeo\ version\ (0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})(-dev)?$ ]] || fail 'Unrecognized Skopeo version'
    major=${BASH_REMATCH[1]} minor=${BASH_REMATCH[2]} patch=${BASH_REMATCH[3]}
    # 1.13.3 is the previously qualified feature floor, not a forever pin.
    # Every later executable must still prove the exact digest-preserving transfer.
    read -r floor_major floor_minor floor_patch <<< "${MIN_SKOPEO_VERSION//./ }"
    (( major > floor_major || (major == floor_major && (minor > floor_minor || (minor == floor_minor && patch >= floor_patch))) )) || fail 'Skopeo below qualified feature floor'
    printf 'Registry transport: %s\n' "$version"
    sha256sum "$(command -v skopeo)"
}

verify_local_transfer() {
    local image=$1 index=$2 work=$3 revision=$4 origin=$5 src
    # Preserve the strictly inspected archive and all blobs; do not ask
    # Skopeo to unpack a root-owned archive as an unprivileged user.
    python3 -B tools/inspect-oci.py "$image" "$index" "$revision" --layout-directory "$work/source-layout" --origin "$origin"
    src="oci:$work/source-layout:candidate"
    skopeo inspect --raw "$src" > "$work/index.json"
    [[ sha256:$(sha256sum "$work/index.json" | cut -d ' ' -f1) == "$index" ]] || fail 'Transfer index mismatch'
    skopeo copy --all --preserve-digests "$src" "oci:$work/layout:verified"
    skopeo inspect --raw "oci:$work/layout:verified" > "$work/local-index.json"
    python3 -B tools/compare-layout.py "$image" "$work/layout" "$work/local-index.json" "$index"
}

verify_anonymous_transfer() {
    local image=$1 index=$2 target=$3 work=$4
    skopeo inspect --raw --no-creds "$target" > "$work/published.json" || fail 'Anonymous registry inspection failed'
    cmp "$work/index.json" "$work/published.json" || fail 'Published index differs; stop and investigate'
    skopeo copy --all --preserve-digests --src-no-creds "$target" "oci:$work/roundtrip:verified"
    skopeo inspect --raw "oci:$work/roundtrip:verified" > "$work/roundtrip-index.json"
    python3 -B tools/compare-layout.py "$image" "$work/roundtrip" "$work/roundtrip-index.json" "$index"
}

require_tag_absent() {
    local target=$1 auth=$2 work=$3
    if skopeo inspect --raw --authfile "$auth" "$target" > "$work/existing" 2> "$work/error"; then
        fail 'Version tag exists; no overwrite'
    fi
    grep -Eiq 'manifest unknown|name unknown' "$work/error" || fail 'Cannot establish tag absence'
}

# GHCR creates a package private on its first push, and a private package
# fails the anonymous check only after the version tag has been written.
# An existing package must already be anonymously readable before any push.
require_public_package() {
    local target=$1 work=$2
    if grep -Eiq 'name unknown' "$work/error"; then
        printf 'Registry package does not exist yet; make it public after this first push\n'
        return
    fi
    if skopeo inspect --raw --no-creds "$target" > "$work/anonymous-existing" 2> "$work/anonymous-error"; then
        fail 'Version tag exists; no overwrite'
    fi
    grep -Eiq 'manifest unknown' "$work/anonymous-error" || fail 'Registry package is not anonymously readable; make it public before publishing'
}
