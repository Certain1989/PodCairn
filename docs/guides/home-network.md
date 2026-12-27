# At home or over a VPN

[Quickstart](quickstart.md) · [Operator guide](../operator-guide.md) · [Project overview](../../README.md)

PodCairn doesn't have to be reachable from the internet. This page replaces the `caddy`
part of the [quickstart](quickstart.md); everything else there stays the same. It needs no
open port on your router.

**The network decides who can reach the server, not these examples.** They publish port 443 on
every address of the server. So use them on a server behind your router, whose firewall
refuses connections from the internet, over IPv6 as well. On a rented server or one with a
public address, put the VPN address in front of the port, for example
`ports: ["10.8.0.1:443:443"]`.

HTTPS is still required, so the question is where the certificate comes from:

| | [Your own domain](#with-your-own-domain) (recommended) | [Your own certificate authority](#without-a-domain) |
| --- | --- | --- |
| You need | A domain at a DNS provider with an API | A name that only your network knows |
| On each device | Nothing | Install and trust a certificate |
| Podcast apps | Same as with a public server | Only apps that accept certificates you installed |

**Your podcast app must run in the same network.** Some services fetch feeds with their own
servers instead of from your device. Those can't reach a private address, whichever way
you choose.

## With your own domain

Caddy proves that the domain is yours through a temporary DNS entry (the *DNS-01
challenge*). Nobody has to reach your server for that.

1. At your DNS provider, point the name to the **private** address of the server, for
   example `podcasts.example.com` to `192.168.1.10`, or to its address in the VPN. Anyone can
   look up that address, but not reach it.
2. Create an API token that may change this domain only, and add it to `.env`:

   ```sh
   CF_API_TOKEN=your-token
   ```

3. In `compose.yaml`, replace the `caddy` service and add `configs`. This example is for
   Cloudflare, with a token that has *Zone: Read* and *DNS: Edit*. For another provider use
   its module from [caddy-dns](https://github.com/caddy-dns) in both places that say
   `cloudflare`, and the settings from its description:

   ```yaml
     caddy:
       build:
         dockerfile_inline: |
           FROM caddy:2-builder AS builder
           RUN xcaddy build --with github.com/caddy-dns/cloudflare
           FROM caddy:2
           COPY --from=builder /usr/bin/caddy /usr/bin/caddy
       restart: unless-stopped
       ports: ["443:443"]
       environment:
         CF_API_TOKEN: ${CF_API_TOKEN:?}
       configs:
         - source: caddyfile
           target: /etc/caddy/Caddyfile
       volumes:
         - caddy:/data

   configs:
     caddyfile:
       content: |
         ${PODCAIRN_DOMAIN:?} {
           tls {
             dns cloudflare {env.CF_API_TOKEN}
           }
           reverse_proxy podcairn:8080
         }
   ```

   This needs Docker Compose 2.23.1 or newer. The first start builds Caddy with the module,
   which takes a few minutes.

Then continue with [step 3 of the quickstart](quickstart.md#3-start).

If the name can't be found at home although the DNS entry exists, your router probably drops
public names with private addresses (*DNS rebind protection*). Allow your domain there. If Caddy
reports that the DNS entry never appears, your own DNS server is answering for the domain: add
the line `resolvers 1.1.1.1` below `dns cloudflare`.

## Without a domain

Caddy creates its own certificate authority. Browsers and apps trust it only after you
install its certificate on each device.

1. Choose a name ending in `.home.arpa`, which is reserved for home networks, and let the DNS
   server of your router or VPN point it to the server. Use it in `.env`:

   ```sh
   PODCAIRN_DOMAIN=podcasts.home.arpa
   ```

2. In `compose.yaml`, change two lines of the `caddy` service:

   ```yaml
       command: caddy reverse-proxy --internal-certs --from ${PODCAIRN_DOMAIN:?} --to podcairn:8080
       ports: ["443:443"]
   ```

3. Start as in [step 3 of the quickstart](quickstart.md#3-start), then copy the certificate of the
   authority and install it on your devices as a trusted CA certificate:

   ```sh
   docker compose cp caddy:/data/caddy/pki/authorities/local/root.crt .
   ```

**Check your podcast app first.** On Android, an app accepts a certificate you installed only if its
developers allowed that. If the browser opens PodCairn but the app reports a certificate
error, use your own domain instead. Keep the `caddy` volume: without it Caddy creates a new
authority, and every device needs the new certificate.
