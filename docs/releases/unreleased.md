# Unreleased

Changes since the [2.0.0-beta.2 notes](v2.0.0-beta.2.md).

> [!IMPORTANT]
> The catalogue is now schema 35 and there is no conversion from beta 2: start
> with a fresh archive and add the podcasts again. Keep the old archive until
> the new one is complete.

## Added

- **Backup now** is on the backup settings page and needs no confirmation box. A backup
  now contains the saved settings (snapshot format 3).
- An archive moves to another machine with one backup folder in the new
  config directory and a copy of the media directory. Every file is checked
  before the archive continues; podcasts stay paused and RSS credentials wait
  for review. See [Move to another installation](../guides/backup-and-restore.md#move-to-another-installation).
- **Stop now** drops the download in progress. Pause and Unsubscribe are accepted at any
  time and take effect after the current episode.
- The username of a private feed is short and can be chosen. The password
  stays long and generated.
- Counts, episode states, verification and backup results stay current without
  a reload. Without JavaScript each section shows its time and a refresh link.
- The log explains refused sign-ins by stage, undelivered feeds, withheld show
  notes and titles, denied feed credentials, refused actions and failed
  backups, each without private values. See
  [Reading the log](../operator-guide.md#reading-the-log).

## Changed

- Scheduled verification is on by default: daily, up to 8 GiB and 512 files per
  pass. New files are checked soon after they arrive, outside these limits.
- **Verify podcast** works through the whole podcast with progress and cancel
  instead of stopping after 1 GiB.
- The audio format setting lists only the formats the feed offers and shows
  the saved choice.

## Fixed

- The first subscription to a private feed gets the complete feed instead of a
  503, also with very large recordings, after a restart and during downloads.
  Files are not read again while they are unchanged.
- Private RSS can be published, rotated and revoked while the podcast is
  downloading.
- Show notes are no longer withheld because a public link in them looks
  opaque, contains an ordinary redirect target, or was run together with the
  next word by the publisher. A show or episode title is no longer hidden
  because a media or artwork address repeats it as readable words. Whatever the
  subscription's own feed address carries stays private.
- A podcast whose episodes or companion files are still being fetched shows
  "In progress" instead of "Degraded", keeps its title while a request is open,
  and lists companions that were not tried yet as pending rather than
  incomplete.
- Sign-in accepts additional callback parameters from an identity provider, as
  the OAuth standard requires.
- The podcast heading no longer shows a doubled separator dot.
