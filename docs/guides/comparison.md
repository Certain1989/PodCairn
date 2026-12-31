# Comparison with similar projects

[Project overview](../../README.md) · [Quickstart](quickstart.md)

As of December 2026, from the documentation and source code of each project. They change;
corrections are welcome.

**In short:** PodCairn keeps what a publisher released, unchanged, for as long as you want, and hands
it to the podcast app you already use. If you want to listen in the browser, share one server
with a family or sync your progress, Audiobookshelf or PodFetch fit better.

| | PodCairn | [Uguisu](https://github.com/Suzora/Uguisu) | [Podcast Archiver](https://github.com/prinzwalium/podcast-archiver) | [Podstash](https://github.com/lucasroesler/podstash) | [Audiobookshelf](https://github.com/advplyr/audiobookshelf) | [PodFetch](https://github.com/SamTV12345/PodFetch) | [Podgrab](https://github.com/akhilrex/podgrab) |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Made for | Keeping podcasts | Keeping podcasts | Keeping podcasts, or mirroring their feeds | Keeping podcasts, simply | Audiobooks and podcasts | Listening to podcasts | Downloading podcasts |
| Built-in player | No | No | No | No | Yes, also its own mobile apps | Yes, also its own Android app | Yes |
| Users and synced progress | One administrator, no progress | One account, no progress | Several users with their own podcasts through OpenID Connect, no progress; without it no sign-in | No | Yes | Yes | No users; episodes can be marked as played |
| Downloaded audio | Kept byte for byte | Kept as received | Kept as received; replaced when the publisher uploads a new file, unless turned off per podcast | New tags and cover written into MP3 files | New tags written, audio not re-encoded | New tags written; optional conversion and volume adjustment | Kept as received |
| Automatic deletion of old episodes | Never | No | Episodes that the publisher removes are deleted too, unless the podcast is set to archive | No | Optional | Optional | No |
| Feed for other podcast apps | Login or private address per podcast and app | Private address per podcast, and one for all podcasts | Private addresses per podcast or for several podcasts together | Open to anyone who reaches the server | Per podcast on request; no login, the address is enough | With a key per user in the address when sign-in is on | Open, or with the password of the server |
| Where its state is kept | SQLite | SQLite, can be rebuilt from files in the archive | SQLite | JSON files | SQLite | SQLite or PostgreSQL | SQLite |
| License | MIT | AGPL-3.0 or later | MIT | MIT | GPL-3.0 | Apache-2.0 | GPL-3.0 |
| Last change (as of December 2026) | December 2026, in beta | December 2026, in early development | November 2026 | August 2026 | December 2026 | December 2026 | July 2022, apart from one dependency update |

## What is different from Podstash

PodCairn began as a fork of [Podstash by Lucas Roesler](https://github.com/lucasroesler/podstash).
Both archive podcasts without a player, run as one Go program and keep readable file names. Since
then most of it has been rewritten:

- **Files stay as published.** Podstash writes title, show, description and cover into each MP3. PodCairn
  keeps the original bytes, records their checksum and checks them again later.
- **Downloads are examined.** A recording is decoded completely once before it goes into the folder of
  its podcast. Damaged or cut-off files are reported instead of passing as complete,
  and for many damaged ones podcast apps get a [repaired copy](storage.md#repaired-copies-for-podcast-apps)
  while the original stays unchanged.
- **More than the audio.** Show notes and the images in them, chapters, transcripts and the artwork of
  each episode are archived where the publisher offers them.
- **Changes by the publisher.** If a feed moves or gets new episode IDs, PodCairn holds back what it
  can't match with certainty, shows it and asks. Episodes that disappear from the feed stay archived.
- **Sign-in is required.** The web interface and every feed need a login or a private address, and
  HTTPS. Podstash has no sign-in of its own and leaves that to your network or proxy.
- **SQLite instead of JSON files.** It comes with backups, restore, notifications about
  problems and upgrades between versions.

Podstash is the better choice if you want something much smaller, with one directory and plain JSON
files. An existing Podstash directory can't be imported into PodCairn; add
the feeds again, for example with an [OPML export](../operator-guide.md#opml).

## What is different from Uguisu

[Uguisu](https://github.com/Suzora/Uguisu) has almost the same aim: it keeps the original files, checks
them again regularly, also archives transcripts, chapters and images, and hands everything to your podcast
app through private feeds. The two projects are independent of each other.

What PodCairn does differently:

- **Downloads are decoded.** PodCairn decodes a recording completely before it goes into the folder of
  its podcast, so it notices a file that was already damaged or cut off at the publisher. Uguisu
  refuses empty files and web pages, and compares checksums from then on.
- **Repaired copies.** For many damaged recordings, podcast apps get a playable
  [copy](storage.md#repaired-copies-for-podcast-apps) without the broken parts. Nothing is encoded
  again, and the original stays as it arrived.
- **New episode IDs.** If a publisher gives old episodes new IDs, PodCairn holds back what it can't match
  with certainty and asks. Uguisu recognizes episodes by their ID and archives such episodes again.
- **Replaced audio.** PodCairn says when the publisher offers a new file and lets you decide for
  each episode. In Uguisu, a setting per podcast decides whether new files are archived too.
- **Feeds for each app.** Every app can have its own login or address, which you can withdraw without
  affecting the others. In Uguisu, all apps share one address per podcast.
- **Backups of everything.** While it is stopped, PodCairn can write a checked backup that includes the
  recordings, and restore it. Uguisu copies its database every day and leaves the files to your backup program.

What Uguisu offers and PodCairn doesn't:

- An archive that explains itself: metadata, checksums and every version of the feed are plain files
  next to the recordings, and the database can be rebuilt from them.
- Import of episodes that you have already downloaded.
- One feed with the newest episodes of all podcasts, search in transcripts, and an interface in
  German.
