# Backup and recovery reference

[Operator guide](../operator-guide.md) · [Project overview](../../README.md)

**Version 2.0.0 (schema 40).** For version 1.0.0, use its [tagged guide](https://github.com/Certain1989/PodCairn/blob/v1.0.0/docs/operator-guide.md).

[Backup and restore](#backup-and-restore) · [Restore to a different service identity or permission profile](#restore-to-a-different-service-identity-or-permission-profile) · [Catalogue backups](#catalogue-backups) · [Move to another installation](#move-to-another-installation) · [Explicit catalogue-only recovery](#explicit-catalogue-only-recovery) · [What is tested](#what-is-tested)

## Backup and restore

> [!IMPORTANT]
> A catalogue backup contains the database and settings, not your recordings. Copy the media directory and the deployment's external secrets as well. An OPML export is only a list of feeds.

| Task | Supported command or control |
|---|---|
| Complete stopped-writer backup | `podcairn backup /full-backup` (also writes `/full-backup.health.json`) |
| Restore to empty roots | `podcairn restore /full-backup` |
| Rebuild from a verified logical export | `podcairn restore-logical /full-backup` |
| New service identity or permission profile | Explicit `--remap` on restore |
| Database and settings, scheduled or on demand | Settings → Backups: **Backup now** and the schedule |
| Move to another machine | A backup folder in the new `/config` and a copy of `/media`; see [below](#move-to-another-installation) |

### Complete backup

Application-owned storage names are visible, including the reserved private
media directory, staging and recovery paths, and incomplete backup markers.
Visibility does not grant access: keep private permissions and explicitly mask
`podcairn-private` from consumers. Do not copy a live SQLite archive with shell
globs; use the supported complete both-root backup procedure. Unknown hidden
files are not removed automatically.

> [!WARNING]
> SQLite database and rollback-journal files form one recovery unit. Never
> replace a catalogue or settings database while retaining a journal from
> another copy or point in time, even when both belong to the same archive.
> Native SQLite recovery cannot reliably detect such a mixed generation and
> may replay unrelated pages. This manual recombination is unsupported.
> Use the verified backup and restore commands, or a coherent filesystem copy
> of both roots after a clean writer shutdown. If shutdown was unclean,
> preserve the complete original database and journal together before
> attempting recovery; do not delete, substitute or mix journal files.

**With Docker Compose**, in the directory of the Compose file. The command runs in the service's
own configuration, with its user, directories, credentials and secret files, so that the backup
checks and records what your installation really uses. Only the backup directory is added; it
belongs to the same user:

```bash
docker compose stop podcairn
sudo install -d -m 0700 -o 12345 -g 12345 /mnt/backup/podcairn /mnt/backup/podcairn/2026-01-31
docker compose run --rm --no-deps -v /mnt/backup/podcairn:/backups podcairn \
  backup /backups/2026-01-31 && echo "Backup complete and verified"
```

Look at the result before you go on. The line `Backup complete and verified` must be there. The
report beside the backup, `sudo cat /mnt/backup/podcairn/2026-01-31.health.json`, counts files that
are `missing` or have a `mismatch`: the backup holds the archive as it is, including damage that
was there before. The backup ends without a result if something can't be copied completely: a
file that can't be read, even in part, one that changes meanwhile, a nested subvolume or dataset,
or a problem on the backup drive. The log says where it stopped, by name or
[by number](#finding-a-file-by-its-number). A file that the disk
refuses to read can be [repaired](recovery.md#files-that-the-disk-refuses-to-read) first. Then
start PodCairn again, also if you want to repeat a failed backup later:

```bash
docker compose start podcairn
```

- Mount the directory **above** the backup, as here, because the report is written beside it. If
  only the backup directory itself is mounted, the command ends with an error although the
  backup is complete.
- Use a local disk with ext4, XFS, Btrfs or ZFS for the backup. Other drives, such as a network
  share, are allowed here, unlike for the archive and for scheduled backups. But nobody has tested
  whether they keep what they have confirmed, so the command warns you. Then try a
  [restore](#what-is-tested) from that copy, and keep another one on a local disk.
- Passwords in the environment and secret files outside the two archive directories are not in
  the backup. It records only which ones were in use, so keep them separately.
- A one-off container with `MANAGEMENT_MODE=headless` can also write a complete backup of both
  directories. It then neither checks nor records the sign-in and certificate files.

In general: with the writer stopped, use `podcairn backup /full-backup` into a pre-existing,
empty, private service-owned external directory, separate from both archive
roots. The command also creates a private sibling report at
`/full-backup.health.json`; that path must not already exist. In this example
`/full-backup` is a separately provisioned full-bundle
destination, not the scheduled `/backup/catalogue` snapshot location. Never
reuse a populated snapshot directory as a full-bundle destination. It contains both trees,
a content/alias manifest, and
`catalogue.jsonl` (portable encoding version 1, separate source schema version
and exact schema fingerprint, typed row records and end count; integers
lossless, BLOBs base64). The supported bundle manifest is version 4,
kind `v4`, and the oldest supported source schema is v39. These three identities
are independent. The separately versioned SQLite local settings store is format 3. Its closed,
verified bytes and binding are source evidence in the bundle. Bootstrap mode,
required external input names and verified file-reference evidence are recorded
without storing environment credential values; external secrets must be retained
separately. Optional directory credentials must remain outside both archive
roots. Missing or invalid optional external directory credential references
do not prevent backup; a configured in-root directory credential path is
accepted only if its absence is proved and remains consistent with the
inventory. An existing or unsafe in-root directory credential path prevents
backup rather than copying possible credential material. Required active Basic
verifier and TLS file references must qualify; supported references to protected
files within config are verified against the copied inventory. OIDC secret files
remain external. Prefer separate private credential mounts for all modes and
back them up independently. Correct deployment configuration without discarding
archive files.

Bundles of an unknown or newer version are refused. Restore reconstructs the
verified source schema using embedded DDL before any supported forward
transition; no backup-supplied SQL runs.
Schema 39 upgrades to schema 40 this way, also when an older backup is restored. For a backup of
an earlier schema, see [older archives](installation.md#older-archives). Keep this entire bundle private.

The sibling `backup-health/v1` report is separate from the sealed bundle and
is bound to the exact bundle manifest digest and logical catalogue digest. It
summarizes whether expected audio, protected originals, covers and companions
matched their recorded byte baselines when the stopped copy was made. A
`baseline_match` is a size, digest and ownership observation; it is not a fresh
codec or media qualification. `missing`, `mismatch` and
`unknown_or_unbaselined` remain distinct. The report is private because archive
identity and recovery state are sensitive. It is not restore authority. If the
bundle copy completes but the sibling report cannot be written, the command
reports that the copy was verified and the report is unavailable; preserve the
bundle and inspect the report path separately. A degraded audio baseline does
not make a faithful bundle copy fail, and the copy result alone does not mean
all archived bytes are healthy.

### Finding a file by its number

When a complete backup stops at a file, the log names it only if PodCairn knows it as a file of the
archive. Any other name can be private, so the log gives the directory and the inode number instead,
as in `folder=media inode=4711`. The same happens if a file fails only while it is being copied. Look for the
number in that directory on the host, here for the media directory `/srv/podcairn/media`:

```bash
sudo find /srv/podcairn/media -inum 4711
```

The root of a Btrfs subvolume always has the number 256, so there can be several results. With
`folder=podcairn-private/recovery`, look in that folder of the media directory. With
`folder=backup/media` or `folder=backup/config`, the file is in the backup itself, in its directory
of that name. If a file can't be written to the backup drive, the log gives no file but the reason:
`disk-full` or `write-error`.

### Restore a verified bundle

`podcairn restore /full-backup` targets distinct empty config/media mounts and
preflights the manifest, logical export, full SQLite integrity and reference
files before copying. Inventory and manifest records are traversed incrementally;
there is no fixed aggregate entry count, manifest byte limit or archive byte
ceiling. Individual records, path depth, safe ownership, checked arithmetic and
actual disk-space admission remain bounded. Restore verifies copied contents and
alias topology, then checks the restored catalogue and settings before clearing the restore hold.
`podcairn restore-logical /full-backup` performs the same checks on a coherent native
backup and rebuilds the initial schema from its bounded JSONL export on empty
clone mounts instead of copying the database file. It is not a salvage command
for a damaged or incomplete bundle. In-flight intent identities remain held
on either restore path; no automatic intent rebinding. Choose the destination bootstrap independently and supply its required external
credentials and certificates; references within config must designate verified
copied files. Source machine preferences are not automatically applied. A fresh
bound local store is initialized at destination defaults; explicit environment
preferences remain transient. `--reuse-local-settings` preserves the verified
source preference record when intentionally restoring to the same deployment
identity; it cannot be combined with `--remap`. Both modes retain the protected
source evidence in the backup. Both operations
reserve disk space on the destination devices before writing, including
space for the final catalogue transaction and its journal. An unexpected failed
operation preserves partial state, not an overwrite retry. An uncertain
catalogue transaction or acquisition whose intent cannot be resolved stops
the service; restart only to reopen and reconcile with the archive's writer
locks held. Unknown staging files remain untouched
and are reported as degraded health without exposing their names.

### Restore to a different service identity or permission profile

Use `podcairn restore --remap /full-backup` or `podcairn restore-logical --remap /full-backup`
only for a deliberate new destination. Stop the destination writer and prepare
separate empty config and media mounts for the new non-root service UID/GID.
Explicitly select `MEDIA_PERMISSION_PROFILE=private` (both roots 0700) or
`shared` (config 0700, media 0750); for shared specify `MEDIA_READER_GID`
equal to the new service primary GID. Leave `MEDIA_READER_GID` unset for a
private destination. Run the restore as that service, never
as root. The command does not change ownership of existing files or mounts.

Keep the original complete backup unchanged. Provision a separate private
transport copy, owned by the new service UID/GID, preserving every relative
path, byte, timestamp, file mode and in-tree hardlink relationship. The bundle
root and its `config` and `media` directories must remain 0700. Do not edit the
manifest or database, follow symlinks, or use a copy containing mixed original
owners, ACLs or out-of-tree aliases. The trusted administrator may assign the
new UID/GID to this disposable transport copy, not to the existing archive.
External secrets still need independent secure provisioning for the chosen
destination bootstrap.

The manifest and catalogue must agree on original ownership and profile; the
transport copy must match their inventory after only the numeric owner mapping.
New destination objects use the selected identity. If the binding changes,
private files, protected originals, staging, recovery and in-flight hardlinks
remain private; only exact qualified, owned published media and artwork are
made readable by the shared reader group. Unknown or damaged bytes are retained
privately. A symlink outside the private media namespace is refused when
remapping to a shared profile rather than exposing its target text. Inspect
recorded unresolved evidence before any further operation. Copied intent
identities remain held and copied RSS grants require individual review, as in
ordinary restore. Keep consumers disconnected until restore has completed and
its private masks and read-only mounts are independently established.

<a id="optional-scheduled-catalogue-snapshots"></a>
## Catalogue backups

![Catalogue backup settings (synthetic browser capture).](../screenshots/catalogue-backups.png)

The native worker is disabled by default; the service does not require a backup
volume. To enable it, provision a separate private, service-owned directory on
a local disk with ext4, XFS, Btrfs or ZFS and mount it at `/backup` (0700, correct non-root
UID/GID, no extended ACLs). A suitably provisioned Docker named volume or bind
mount is supported. Never share this mount with a consumer or expose it via RSS.
For example, add to the writer's existing run arguments:

```bash
--mount type=bind,src=/path/to/private-backup,dst=/backup
```

In management, open **Settings → Backups** to configure the policy, then select
days, a local clock time, an explicit IANA timezone and the number of copies to
retain. **Backup now** on the same page writes a backup at once; it is also
under **Storage → Backups**. The offered default is daily at 03:00 UTC, seven copies, initially
disabled. Zero disables the schedule and never deletes copies. While the schedule is on,
every new backup that was verified, also one from **Backup now**, removes the copies
beyond that number. While it is off, **Backup now** works too and never removes older copies. Missed runs coalesce into one attempt;
nonexistent civil times are skipped, repeated times run once at their first
occurrence. Settings cannot be changed during an admitted attempt. Cancellation
stops copying and future pruning; a publication or the removal of one older copy that
has begun is finished. Restart never invents success for an
interrupted attempt. A backup that fails or is stopped tries to remove its unfinished copy. It
deletes only the files that it has written itself, so a folder with anything else in it stays. If
the copy can't be removed, the log names its folder. Then, or if PodCairn is killed meanwhile, a folder
`pending-…` stays under `/backup/catalogue`. If it is killed while it removes an older copy, the
rest stays as `pruning-…` or, rarely, `removing-…`. Later backups then say that some older copies
could not be checked or removed, and the log names these folders. If there is nothing of yours in
one, you can delete it while PodCairn is stopped. If one older copy can't be removed, the
others are removed all the same.

PodCairn only removes something from a backup or report folder that belongs to its own user
with mode 0700, so that nobody else but root can exchange files there in that moment. The drive
must be able to rename without replacing anything. NFS and some FUSE drives can't: a backup to
one fails before anything is copied, and the *Backup* page and the log give this as a possible
reason. One empty folder `pending-check` then stays under `/backup/catalogue`. It is used for
the next attempt, so the name is reserved for PodCairn. If something else has it, each attempt
on such a drive leaves an empty folder `pending-…` instead, which the log names.

Each copy uses SQLite's online backup API, yielding between bounded page
batches, with a separate read connection, elapsed-time and free-space admission.
If frequent saves keep it from ending, they wait for a moment until the copy is complete.
It is not a copy of a live database file. The worker checks the dedicated
mount, distinct root identity and private task ownership; it never falls back
into `/config`, `/media` or the container root. Failed or unconfigured backup
storage is not a readiness failure. The archive's ordinary scheduler does not
wait for snapshot work. A completed directory under `/backup/catalogue` contains
`podcairn.sqlite` (the catalogue database), `settings.sqlite` (the saved
settings) and `snapshot.json` (snapshot format 3, independent of catalogue
schema) with the exact schema and byte digests.
Only verified owned copies can rotate after a newer verified durable publication; foreign, partially published and partially
pruned entries remain held for operator investigation. The backup itself is then still
complete and does not count as failed; the log says how many entries were kept and whether
they are unfinished or could not be verified. Copies of an earlier version whose schema this
version no longer reads count and rotate like the others: they are verified by their
recorded digests, not by opening the database. Restoring one needs a version that reads its
schema. A recorded success is
not a guarantee that a copy has remained readable. Keep independent backups,
protect the backup mount at rest, and do not manually edit this namespace.

A snapshot contains private catalogue metadata, upstream credential evidence
and consumer verifiers. It does **not** contain archived media, file-backed
companions, container settings, external credentials or keys. Keep a copy of the
media directory as well: PodCairn leaves copying your recordings to your
own tools.
If all catalogue copies are lost, ordinary archived files remain usable, but
PodCairn cannot safely reconstruct complete identity, metadata, history and
ownership from those files; do not initialize over them.

### Move to another installation

A move takes one backup folder and a copy of the media directory.

1. On the old installation, pause all podcasts and let the current episode
   finish. Open **Settings → Backups**: if it says **Not ready to move yet**,
   it is better to wait for the listed file work, because that isn't moved.
2. Press **Backup now**, wait for the result, then stop the old container. Do
   not start it again: two running copies of one archive drift apart.
3. Copy the complete media directory, including `podcairn-private`, with
   ownership, permissions and links, for example `rsync -aH` or `cp -a`, to
   a local disk with ext4, XFS, Btrfs or ZFS.
4. Give the new installation an empty config directory and put only the
   newest `snapshot-…` folder into it, under its original name with all three files.
   Both directories must belong to the same numeric user and group as before.
   For another user or permission profile use the
   [complete backup with `--remap`](#restore-to-a-different-service-identity-or-permission-profile).
5. Carry over what the backup does not contain: the container's environment,
   password or hash file, OIDC secret, TLS files and directory credentials.
   Keep `PUBLIC_ORIGIN`, or every podcast client has to subscribe again.
6. Start the container normally. It reads every archived file once and compares
   it with the backup before it continues, which takes a while for a large
   archive; the log says when it starts and when it is done.
7. Review the network rules and RSS credentials under **Problems**, turn
   distribution and the backup schedule on again, and resume the podcasts. Podcasts stay
   paused until then so that nothing happens unseen.
   Afterwards you can delete the backup folder from the config directory.

If an archived file is missing or different, the move is refused, the log names the
reason and nothing in the media directory is changed. Correct the copy and
start again. If the files are really gone or were replaced since the backup, accept that
as described [below](#explicit-catalogue-only-recovery). If the new config directory then holds
more than the backup folder, leave it as it is, and copy the backup folder into another empty
config directory for the next try.

### Explicit catalogue-only recovery

The same check can be run by hand with the writer stopped, for example to go
back to a backup after the catalogue was lost while the media directory and
the config directory's binding files survived:

```bash
podcairn restore-catalogue /backup/catalogue/snapshot-EXAMPLE
```

Preserve all original evidence and work on copies of the roots. The service
identity and permission profile must be the original ones. The config directory is either
empty, in which case the settings come from the backup, or still has its own bound
`settings.sqlite` and lock files, which are kept; a corrupt or
journal-bearing settings store is refused. Use a completed snapshot directory with its original
`snapshot-…` name and all files. The config directory must not contain a catalogue, SQLite
journal/WAL/SHM or pending restore marker. **Never remove a live catalogue** to
make this command succeed.

The executable verifies the snapshot, both root bindings and locks, current
configuration, then the complete expected archived audio, sidecar artwork and
file-backed companion inventory including digests, permissions and topology.
The archive may have gone on after the backup:

- **Files written since then** stay where they are. The backup doesn't know them, so they are
  listed as unknown and no new file takes their name. Newer episodes are downloaded again,
  under another name, if the publisher still offers them. A newer cover in the folder keeps
  a new one from being stored, and a podcast with unknown files in its folder can't be deleted
  until you have moved them away. `podcairn inventory-report` names all such files.
- **Archived files that are missing or have other bytes**, for example because they were
  deleted or replaced by a repair since then, cause a refusal, because an incomplete copy of
  the media directory looks the same. The log names up to 20 of them. If the media directory is
  complete, run the command with `--accept-missing` before the folder. The files are then marked
  as missing or changed and listed under **Problems**:

  ```bash
  podcairn restore-catalogue --accept-missing /backup/catalogue/snapshot-EXAMPLE
  ```

- **Recordings that were private during the backup** and that PodCairn has moved to the podcast's
  folder since then count as missing, too. The file in the podcast's folder is only an unknown one
  for the backup, even with the same bytes, because nothing shows who put it there. You can keep the
  recording without `--accept-missing`: move the file from the podcast's folder to the path under
  `podcairn-private` that the log names, set its permissions to `0600`, keep its owner, and run the
  command again. If the folder there is gone, create it with the permissions `0700` and the same
  owner. PodCairn then moves it to the podcast's folder by itself if it still can be offered.
- **Work that was under way during the backup** ends. Downloads start again. One that was
  complete and checked, and only about to get its name, counts as archived. If its file isn't there
  or has other bytes, it is listed as missing or changed under **Problems**, without
  `--accept-missing`, and you can have it downloaded again there. Repairs and changes of covers
  are dropped, and a podcast whose deletion was confirmed is gone. If some of its files are still there, they stay as unknown files.

Another owner or type, other permissions, or a second name of a file are mistakes of the
copy and always cause a refusal, and the log names the file. No media file is changed, moved or
deleted. If PodCairn was killed at the moment when it put a file in place, the same file can have
a second name in `podcairn-private/staging`. Remove that second name, not the one in the
podcast's folder, and run the command again.

A backup from before a database upgrade is upgraded in the same step. PodCairn writes no further
copy to `config/backups` then, because the backup is that copy: keep it. What is already in
`config/backups` stays as it is.

Refusal before copy does not alter media
or create a destination catalogue; an interruption after copy begins leaves a
pending marker and refuses startup or another overwrite. Preserve all partial
state and return to separate qualified recovery copies. The command does not
remap identities; use full archive restore for explicitly remapped deployment.

A successful restore pauses subscriptions, disables distribution and restores
consumer grants for explicit individual review, requires review of any copied
trusted network rules, disables the backup schedule and resets stale backup
attempt evidence. Network policy review and consumer-grant review are separate.
Review upstream credentials and subscription state, check retained media, and
re-enable only the intended
operations and qualified consumer access. A stale snapshot cannot establish
metadata or credentials changed since it was captured. Never assume unavailable
upstream history can be downloaded again.

### What is tested

Restoring, moving and upgrading are tried out in three ways. As of 2.0.0:

**With every change to the code**, automated tests with small synthetic archives:

- Archives that the released versions themselves wrote, at present 2.0.0-beta.6 to
  2.0.0-beta.11, are upgraded and used afterwards: new episodes, extras and private
  RSS. Every recorded detail and every file is compared before and after.
- A backup made by each of these versions is restored with the current one.
- A move with a backup folder and a copied media directory, the complete backup and its
  restore, also for another user or permission profile, and the catalogue-only recovery.
- Restoring a backup after the archive went on: new, missing and changed files, a deleted
  podcast, and backups made during a download or a deletion.
- Refusals: a missing or changed file without `--accept-missing`, a backup that is
  incomplete, and interruptions at many points.

**With a published image**, by hand: a real podcast with several gigabytes of recordings
was moved with the 2.0.0-beta.9 image into a fresh installation, as described under
[Move to another installation](#move-to-another-installation). The archive was complete, and
**Problems** listed what still had to be approved.

**With a larger synthetic archive**, by hand with the code of 2.0.0-beta.10: 821 recordings
of 2 to 101 MB, 16.7 GB together, on a local SSD.

| Step | Result | Time |
|---|---|---|
| Copy moved to an empty config directory | All 821 recordings identical, all episodes archived | 24 s to read and compare |
| The same with one changed byte in one recording | Refused, nothing changed; accepted after the byte was put back | 25 s |
| Complete backup | Written and verified | 93 s |
| Complete restore into empty directories | All 821 recordings identical, all episodes archived | 114 s |

A hard disk takes much longer: every file is read completely, some steps read it more than
once.

**Not tested:** archives of several hundred gigabytes, and restoring on every kind of
storage. A test elsewhere also says nothing about your copy.

### Try your own backup

Restore a backup once into two empty directories on another disk, and look at **Problems** and a
few episodes. Don't approve its logins, and remove it afterwards.

**A complete restore keeps active podcasts active.** At its first start it would load their
feeds and download beside the original. So pause them after the restore and **before** the
first start. Create a new directory with empty `config` and `media` directories for the same user as
in the [quickstart](quickstart.md#1-create-the-directories), and this `compose.yaml`, with the image,
the user and, if you set one, the permission profile of your installation (a shared archive needs mode
0750 for `media`):

```yaml
name: podcairn-trial
services:
  podcairn:
    image: ghcr.io/certain1989/podcairn:2.0.0
    user: "12345:12345"
    read_only: true
    cap_drop: [ALL]
    security_opt: [no-new-privileges:true]
    pids_limit: 512
    volumes:
      - ./config:/config
      - ./media:/media
      - /mnt/backup/podcairn:/backups:ro
    environment:
      MANAGEMENT_MODE: headless
      VERIFY_INTERVAL: "off" # no scheduled checks of the copy
```

```bash
docker compose run --rm podcairn restore /backups/2026-01-31
printf '%s\n' '{"action":"list"}' | docker compose run --rm -T podcairn manage
printf '%s\n' '{"action":"pause","archive":"p-…"}' | docker compose run --rm -T podcairn manage
```

`list` names the `id` of every podcast. Repeat the last command for each one, until `list` shows
`"paused":true` everywhere. These commands need the headless mode without any sign-in settings.
Only then replace `MANAGEMENT_MODE: headless` with the sign-in and address settings for the copy,
with a port or host name of its own, and start it. After a catalogue-only restore
or a move, all podcasts are paused already.
