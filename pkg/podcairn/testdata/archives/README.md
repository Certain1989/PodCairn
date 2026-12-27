# Sample archives of released versions

Each file is a small synthetic archive that the released version itself wrote:
its configuration and media folders and a backup of them, with ordinary,
repaired, private and refused audio, extras in two versions, an episode that has
left the feed and one that is still to be downloaded; from beta 8 on also the
stored checks of a private feed. `released_archive_test.go`
upgrades every one of them and uses it afterwards. Only versions whose schema can
still be opened are kept, see the
[maintenance guide](../../../../docs/maintenance.md#release-preparation).

Never change a file here. After a release, add the archive of that
version and list it in `releasedArchives`:

```sh
git switch --detach v2.0.0-beta.10
PODCAIRN_WRITE_SAMPLE_ARCHIVE=/tmp/v2.0.0-beta.10.tar.gz \
  go test -count=1 -run '^TestWriteReleasedArchive$' ./pkg/podcairn
```

It needs the qualified decoder like the other native tests.
