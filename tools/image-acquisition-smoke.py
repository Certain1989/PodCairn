#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Acquire a synthetic publisher feed with the exact packaged image.

The first beta passed every synthetic test yet failed on ordinary publisher
material: a show-note link whose query contains a literal ';', and an ID3 tag
written by an ad-insertion service (upper-case language code, proprietary
frames, an undecodable picture and the episode's own GUID). This smoke runs the
assembled image under the standard deployment restrictions (non-root,
read-only root, no capabilities, no-new-privileges, noexec /backup) against a
local HTTPS publisher serving only synthetic bytes, adds the feed through the
real management interface and checks titles, public archival, authenticated
RSS delivery with HEAD and range, and unauthorized denial.

Run as root (it binds port 443 on a private Docker bridge and mounts /backup
noexec). Usage: image-acquisition-smoke.py IMAGE AUDIO.mp3
"""
import base64
import contextlib
import http.cookiejar
import http.server
import os
import re
import secrets
import shutil
import ssl
import struct
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

HOST = "publisher.example"
GUID = "smoke-episode-guid-5d2a"
TITLE = "Synthetic Smoke Chronicle"
EPISODE = "Smoke Episode One"


def run(*args, **kw):
    return subprocess.run(args, check=True, text=True, capture_output=True, **kw).stdout.strip()


def logs(cid):
    # The application logs to stderr; failures must show it.
    r = subprocess.run(("docker", "logs", cid), text=True, capture_output=True)
    return (r.stdout + r.stderr)[-6000:]


def frame(fid, data):
    return fid.encode() + struct.pack(">I", len(data)) + b"\0\0" + data


def utf16(s):
    return b"\xff\xfe" + s.encode("utf-16-le")


def synthetic_tag():
    body = b"".join([
        frame("TIT2", b"\x01" + utf16(EPISODE)),
        frame("USLT", b"\x01ENG" + utf16("") + b"\0\0" + utf16("Synthetic summary 42")),
        frame("COMM", b"\x00\x00\x00\x00" + b"\x00" + b"Synthetic comment"),
        frame("PRIV", b"com.example.synthetic.timestamp\x00" + bytes(range(8))),
        frame("TGID", b"\x00" + GUID.encode()),
        # The show-note link the feed itself published: an ordinary
        # published link, not one of the feed's private locators.
        frame("TXXX", b"\x00Ref\x00https://" + HOST.encode() + b"/notes?a=1&b=2"),
        frame("APIC", b"\x00image/\x00\x00image\x00\xc3\xbf\xc3\x98synthetic"),
    ])
    size = len(body)
    sync = bytes([(size >> 21) & 0x7F, (size >> 14) & 0x7F, (size >> 7) & 0x7F, size & 0x7F])
    return b"ID3\x03\x00\x00" + sync + body


def strip_id3(audio):
    if audio[:3] != b"ID3":
        return audio
    s = audio[6:10]
    n = (s[0] << 21) | (s[1] << 14) | (s[2] << 7) | s[3]
    return audio[10 + n + (10 if audio[5] & 0x10 else 0):]


def synthetic_feed(audio, advisory):
    return f"""<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel>
<title><![CDATA[{TITLE}]]></title><link>https://{HOST}/</link>
<itunes:author>Synthetic Narrator</itunes:author>
<description><![CDATA[<p>A synthetic history show. <a href="https://{HOST}/join?plan=1&amp;ref=feed">Join</a></p>]]></description>
<item><guid isPermaLink="false">{GUID}</guid><title>{EPISODE}</title>
<description><![CDATA[Notes with <a href="https://{HOST}/notes?a=1&amp;b=2">a link</a>.]]></description>
<pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate>
<enclosure url="https://{HOST}/audio/one.mp3" length="{advisory}" type="audio/mpeg"/></item>
</channel></rss>""".encode()


def certificates(d):
    run("openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-days", "1",
        "-subj", "/CN=PodCairn synthetic smoke CA", "-keyout", f"{d}/ca.key", "-out", f"{d}/ca.pem",
        "-addext", "basicConstraints=critical,CA:TRUE", "-addext", "keyUsage=critical,keyCertSign")
    for name, sans in (("publisher", f"DNS:{HOST}"), ("management", "DNS:localhost")):
        run("openssl", "req", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-subj", "/CN=" + sans[4:],
            "-keyout", f"{d}/{name}.key", "-out", f"{d}/{name}.csr")
        with open(f"{d}/{name}.ext", "w") as f:
            f.write(f"subjectAltName={sans}\nextendedKeyUsage=serverAuth\n")
        run("openssl", "x509", "-req", "-in", f"{d}/{name}.csr", "-CA", f"{d}/ca.pem", "-CAkey", f"{d}/ca.key",
            "-CAcreateserial", "-days", "1", "-extfile", f"{d}/{name}.ext", "-out", f"{d}/{name}.pem")


class Publisher(http.server.BaseHTTPRequestHandler):
    routes = {}

    def do_GET(self):
        body = self.routes.get(self.path)
        if body is None:
            self.send_error(404)
            return
        self.send_response(200)
        self.send_header("Content-Type", "application/rss+xml" if self.path.endswith(".xml") else "audio/mpeg")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


class Client:
    def __init__(self, origin, ca, user, password):
        self.origin = origin
        ctx = ssl.create_default_context(cafile=ca)
        self.jar = http.cookiejar.CookieJar()

        class NoRedirect(urllib.request.HTTPRedirectHandler):
            def redirect_request(self, *a, **k):
                return None
        self.opener = urllib.request.build_opener(urllib.request.HTTPSHandler(context=ctx), urllib.request.HTTPCookieProcessor(self.jar), NoRedirect, urllib.request.ProxyHandler({}))
        self.auth = "Basic " + base64.b64encode(f"{user}:{password}".encode()).decode()

    def request(self, method, path, form=None, auth=True, headers=None):
        data = urllib.parse.urlencode(form).encode() if form is not None else None
        h = {"Origin": self.origin, "Referer": self.origin + path, **(headers or {})}
        if auth is True:
            h["Authorization"] = self.auth
        elif auth:
            h["Authorization"] = auth
        req = urllib.request.Request(path if path.startswith("https://") else self.origin + path, data=data, method=method, headers=h)
        try:
            with self.opener.open(req, timeout=60) as r:
                return r.status, r.headers, r.read()
        except urllib.error.HTTPError as e:
            return e.code, e.headers, e.read()

    def page(self, path):
        code, _, body = self.request("GET", path)
        assert code == 200, (path, code)
        return body.decode()

    def post(self, path, form, expect):
        page = self.page(path if not path.startswith("/add/") else "/add")
        form = {"csrf": field(page, "csrf"), **form}
        code, headers, body = self.request("POST", path, form)
        assert code == expect, (path, code, body[:200])
        if code == 303:
            return self.page(headers["Location"])
        return body.decode()


def field(page, name):
    m = re.search(r'name="' + re.escape(name) + r'"[^>]*value="([^"]*)"', page)
    assert m, name
    return m.group(1)


def main():
    image, fixture = sys.argv[1:3]
    assert os.geteuid() == 0, "run as root"
    work = tempfile.mkdtemp(prefix="podcairn-acquisition-smoke.")
    network = "podcairn-smoke-" + secrets.token_hex(4)
    cid = None
    mounted = False
    server = None
    try:
        certificates(work)
        audio = strip_id3(open(fixture, "rb").read())
        served = synthetic_tag() + audio
        Publisher.routes = {"/feed.xml": synthetic_feed(audio, len(audio)), "/audio/one.mp3": served}
        run("docker", "network", "create", "--subnet", "172.31.251.0/24", network)
        gateway = "172.31.251.1"
        server = http.server.ThreadingHTTPServer((gateway, 443), Publisher)
        tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        tls.load_cert_chain(f"{work}/publisher.pem", f"{work}/publisher.key")
        server.socket = tls.wrap_socket(server.socket, server_side=True)
        threading.Thread(target=server.serve_forever, daemon=True).start()

        root = f"{work}/archive"
        for d in ("config", "media", "backup", "tls"):
            os.makedirs(f"{root}/{d}")
        shutil.copy(f"{work}/management.pem", f"{root}/tls/cert.pem")
        shutil.copy(f"{work}/management.key", f"{root}/tls/key.pem")
        for d in ("config", "media", "backup", "tls"):
            os.chown(f"{root}/{d}", 65534, 65534)
            os.chmod(f"{root}/{d}", 0o700)
        for f in ("cert.pem", "key.pem"):
            os.chown(f"{root}/tls/{f}", 65534, 65534)
            os.chmod(f"{root}/tls/{f}", 0o600)
        run("mount", "--bind", f"{root}/backup", f"{root}/backup")
        mounted = True
        run("mount", "-o", "remount,bind,noexec,nosuid,nodev", f"{root}/backup")
        password = secrets.token_hex(24)
        port = 18443
        origin = f"https://localhost:{port}"
        cid = run("docker", "run", "--pull", "never", "-d", "--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
                  "--user", "65534:65534", "--network", network, "--add-host", f"{HOST}:{gateway}", "-p", f"127.0.0.1:{port}:8443",
                  "--mount", f"type=bind,src={root}/config,dst=/config", "--mount", f"type=bind,src={root}/media,dst=/media",
                  "--mount", f"type=bind,src={root}/backup,dst=/backup", "--mount", f"type=bind,src={root}/tls,dst=/tls,readonly",
                  "--mount", f"type=bind,src={work}/ca.pem,dst=/trust/ca.pem,readonly",
                  "-e", "SSL_CERT_FILE=/trust/ca.pem", "-e", "MANAGEMENT_MODE=basic", "-e", "LISTEN_ADDR=0.0.0.0:8443",
                  "-e", f"PUBLIC_ORIGIN={origin}", "-e", "AUTH_USER=smoke", "-e", f"AUTH_PASSWORD={password}",
                  "-e", "TLS_CERT_FILE=/tls/cert.pem", "-e", "TLS_KEY_FILE=/tls/key.pem", image, "--init-if-empty")
        assert run("docker", "inspect", "--format", "{{.Config.User}}", cid) == "65534:65534"
        c = Client(origin, f"{work}/ca.pem", "smoke", password)
        for _ in range(30):
            with contextlib.suppress(OSError):
                if c.request("GET", "/healthz")[0] == 200:
                    break
            time.sleep(1)
        else:
            raise SystemExit("management unavailable:\n" + logs(cid))

        # Ordinary operator steps: allow the private test publisher, preview,
        # confirm.
        page = c.page("/settings/network")
        c.post("/settings/network", {"revision": field(page, "revision"), "action": "add", "name": "synthetic publisher", "cidr": gateway + "/32",
                                     "hostname": HOST, "ports": "443", "enabled": "yes", "confirm": "yes"}, 303)
        preview = c.post("/add/rss-preview", {"url": f"https://{HOST}/feed.xml"}, 200)
        assert TITLE in preview and "Synthetic Narrator" in preview and "Nothing is subscribed or archived yet" in preview, "preview"
        c.post("/add/confirm", {"choice": field(preview, "choice"), "confirm": "yes"}, 202)

        folder = f"{root}/media/synthetic-smoke-chronicle"
        deadline = time.time() + 180
        archived = None
        while time.time() < deadline and archived is None:
            if os.path.isdir(folder):
                archived = next((f for f in os.listdir(folder) if f.endswith(".mp3")), None)
            time.sleep(2)
        assert archived and "smoke-episode-one" in archived, ("not archived publicly", logs(cid))
        assert open(f"{folder}/{archived}", "rb").read() == served, "archived bytes differ"
        home = c.page("/")
        assert TITLE in home and "protected" not in home.split(TITLE, 1)[1][:600], "title or public archival"

        # Authenticated generated RSS, as a podcast client uses it.
        podcast = re.search(r'href="/podcasts/(p-[0-9a-f]{32})"', home).group(1)
        c.post("/settings/distribution", {"action": "enable"}, 303)
        manage = f"/podcasts/{podcast}/distribution"
        c.post(manage, {"action": "enable"}, 303)
        created = c.post(manage, {"action": "create", "label": "smoke", "username": "smoke", "credential_type": "basic"}, 200)
        codes = re.findall(r"<code[^>]*>([^<]+)</code>", created)
        feed_url = next(v for v in codes if v.endswith("/feed.xml"))
        user, secret = "smoke", [v for v in codes if re.fullmatch(r"[A-Za-z0-9_-]{40,}", v)][0]
        assert user in codes, "chosen username not shown"
        rss = "Basic " + base64.b64encode(f"{user}:{secret}".encode()).decode()
        for _ in range(30):
            code, _, feed = c.request("GET", feed_url, auth=rss)
            if code == 200:
                break
            time.sleep(2)
        assert code == 200 and EPISODE.encode() in feed and TITLE.encode() in feed, ("feed", code)
        enclosure = re.search(rb'<enclosure url="([^"]+)"', feed).group(1).decode().replace("&amp;", "&")
        code, _, body = c.request("GET", enclosure, auth=rss)
        assert code == 200 and body == served, ("enclosure", code)
        code, headers, body = c.request("HEAD", enclosure, auth=rss)
        assert code == 200 and not body and headers["Content-Length"] == str(len(served)), ("head", code)
        code, _, body = c.request("GET", enclosure, auth=rss, headers={"Range": "bytes=10-109"})
        assert code == 206 and body == served[10:110], ("range", code)
        for auth in (False, c.auth, "Basic " + base64.b64encode(f"{user}:wrong".encode()).decode()):
            assert c.request("GET", enclosure, auth=auth)[0] == 401, "enclosure without RSS credential"
            assert c.request("GET", feed_url, auth=auth)[0] == 401, "feed without RSS credential"
        print("Packaged image: synthetic publisher titles, ad-insertion ID3 forms, public archival, authenticated RSS with HEAD and range, and denial passed.")
    finally:
        if cid:
            subprocess.run(["docker", "rm", "-f", cid], capture_output=True)
        if server:
            server.shutdown()
        subprocess.run(["docker", "network", "rm", network], capture_output=True)
        if mounted:
            subprocess.run(["umount", f"{work}/archive/backup"], capture_output=True)
        shutil.rmtree(work, ignore_errors=True)


if __name__ == "__main__":
    main()
