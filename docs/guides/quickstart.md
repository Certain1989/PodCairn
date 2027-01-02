# Quickstart

[Project overview](../../README.md) · [Operator guide](../operator-guide.md)

From an empty directory to your first podcast in your podcast app. This is the
recommended setup only; every choice left out here is in the [installation guide](installation.md).

**Version 2.0.0.** For a new archive only. For an existing one, see [Updating](installation.md#updating).

## You need

> [!IMPORTANT]
> **Both directories must be on a local disk with ext4, XFS, Btrfs or ZFS (2.2 or newer).**
> PodCairn doesn't start on anything else, such as network storage (NFS, SMB/CIFS). Version 2.0.0
> doesn't start on Btrfs and ZFS either; read [what to know about them](installation.md#btrfs-and-zfs) first.

- A Linux server (amd64 or arm64) with Docker Compose.
- Free space on that disk: 8 GiB and 64 MiB before the first download starts, and on
  disks above 40 GiB 6 GiB and 64 MiB plus 5% of the disk. PodCairn sets this aside
  because one recording may have 2 GiB. If it is missing, episodes wait. **Storage**
  shows what is left for downloads. Both limits [can be changed](ingestion.md#acquisition-and-interface-limits).
- A domain name that points to it, with ports 80 and 443 reachable from the internet.
  Podcast apps need HTTPS, and Caddy obtains the certificate through these ports.

No open ports, only at home or over a VPN? Use the `caddy` part from
[At home or over a VPN](home-network.md) in step 2.

Already running a reverse proxy? Use the
[example without Caddy](installation.md#https-management-with-docker-compose) for steps 2 and 3.

## 1. Create the directories

In a new directory on the disk that will hold the recordings:

```sh
mkdir config media
sudo chown 12345:12345 config media
sudo chmod 700 config media
```

**The user is your choice**, and it is fixed at the first start. `12345:12345` is a number
nothing else uses, which keeps other programs away from the archive; no such account has
to exist. To open the files directly, use your own user instead, often `1000:1000`
(`id` shows it). Use the same numbers here and in the `user:` line in step 2.

## 2. Create two files

`.env`, with your own domain and a password of at least 12 characters:

```sh
PODCAIRN_DOMAIN=podcasts.example.com
PODCAIRN_PASSWORD='choose-a-long-password'
```

`compose.yaml`; adjust `user:` if you chose another user:

```yaml
services:
  podcairn:
    image: ghcr.io/certain1989/podcairn:2.0.0
    user: "12345:12345" # the owner from step 1
    command: ["--init-if-empty"] # first start only, see step 3
    restart: unless-stopped
    stop_grace_period: 30s
    read_only: true
    cap_drop: [ALL]
    security_opt: [no-new-privileges:true]
    pids_limit: 512
    volumes:
      - ./config:/config
      - ./media:/media
    environment:
      MANAGEMENT_MODE: basic
      LISTEN_ADDR: 0.0.0.0:8080
      PUBLIC_ORIGIN: https://${PODCAIRN_DOMAIN:?}
      AUTH_USER: admin # your sign-in name, freely chosen
      AUTH_PASSWORD: ${PODCAIRN_PASSWORD:?}
      TRUSTED_PROXY_HOST: caddy

  caddy:
    image: caddy:2
    command: caddy reverse-proxy --from ${PODCAIRN_DOMAIN:?} --to podcairn:8080
    restart: unless-stopped
    ports: ["80:80", "443:443"]
    volumes:
      - caddy:/data

volumes:
  caddy:
```

## 3. Start

```sh
chmod 600 .env
docker compose up -d
docker compose logs podcairn
```

The log says `PodCairn started`.

Open `https://` and your domain, and sign in with that name and your password.

Then delete the `command:` line of `podcairn` from `compose.yaml` and run
`docker compose up -d` again. From now on PodCairn refuses to start if the archive is
missing, for example because a disk isn't mounted, instead of creating a new one.

## 4. Add a podcast

Open **Add podcast**, paste the feed address and press **Add podcast**. PodCairn starts
downloading and looks for new episodes every hour.

## 5. Listen

1. Once: **Settings → Private RSS → Turn on**.
2. On the page of the podcast: **Private RSS → Turn on for this podcast**.
3. Choose the kind **Private address**, press **Create login** and add the address to your podcast
   app. It is shown only once. Treat it like a password: whoever has it can load this podcast.

Some apps also work with the kind that has a username and password. AntennaPod loads no
artwork that way; see [tested apps](private-rss.md#what-your-podcast-app-needs).

For a large podcast, wait until its *Private RSS* page says that the feed for apps is
[ready](private-rss.md#when-a-feed-is-ready).

The feed lists what is archived so far and grows as more episodes arrive.

## Next

- **Back up `config` and `media` together**, while PodCairn is stopped:
  [Backup and restore](backup-and-restore.md)
- [Update to a new version](installation.md#updating)
- [Get told about problems](../operator-guide.md#administrator-notifications)
- [Everything else](../operator-guide.md#choose-a-task)
