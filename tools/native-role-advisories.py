#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Capture stable fingerprints of the normal build runtime's vendor advisories."""
from datetime import datetime, timezone
import hashlib
import os
import json
from pathlib import Path
import re
import sys
import time
import urllib.request
import urllib.error

REPOS = ('moby/moby', 'moby/go-archive', 'containerd/containerd', 'opencontainers/runc',
         'distribution/distribution', 'podman-container-tools/skopeo')
LIMIT = 8 * 1024 * 1024
FIELDS = ('ghsa_id', 'cve_id', 'summary', 'description', 'severity', 'vulnerabilities',
          'published_at', 'updated_at', 'withdrawn_at')


def require(ok, message):
    if not ok:
        raise ValueError(message)


def projection(rows):
    require(type(rows) is list and len(rows) < 100, 'incomplete vendor advisory inventory')
    result = {}
    for row in rows:
        ident = row['ghsa_id']
        require(re.fullmatch(r'GHSA-(?:[0-9a-z]{4}-){2}[0-9a-z]{4}', ident) and ident not in result
                and row.get('published_at'), 'invalid vendor advisory identity')
        current = {key: row.get(key) for key in FIELDS}
        result[ident] = hashlib.sha256(json.dumps(current, sort_keys=True, separators=(',', ':'),
                                                  allow_nan=False).encode()).hexdigest()
    return result


API = 'https://api.github.com'


class NoRedirect(urllib.request.HTTPRedirectHandler):
    """Refuse every redirect so the token never reaches another location."""

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        raise urllib.error.HTTPError(req.full_url, code, 'refused advisory redirect', headers, fp)


OPENER = urllib.request.build_opener(NoRedirect)


def fetch(repo, *, attempts=2, pause=10, api=API, opener=OPENER):
    url = f'{api}/repos/{repo}/security-advisories?state=published&per_page=100'
    headers = {'User-Agent': 'PodCairn-maintenance', 'Accept': 'application/vnd.github+json',
               'X-GitHub-Api-Version': '2026-03-10'}
    # Shared hosted runner addresses quickly exhaust the anonymous API limit.
    # The job's read-only token only raises that limit for public advisories.
    token = os.environ.get('GH_TOKEN')
    if token:
        headers['Authorization'] = 'Bearer ' + token
    for attempt in range(attempts):
        try:
            with opener.open(urllib.request.Request(url, headers=headers), timeout=25) as response:
                require(response.geturl() == url and 'rel="next"' not in response.headers.get('Link', ''),
                        'unexpected vendor advisory redirect or additional page')
                data = response.read(LIMIT+1)
            break
        except urllib.error.HTTPError as exc:
            if 300 <= exc.code < 400 or attempt + 1 == attempts or exc.code not in (403, 429, 500, 502, 503, 504):
                raise SystemExit(f'Build runtime advisory acquisition failed (HTTP {exc.code})') from None
            time.sleep(pause)
    require(len(data) <= LIMIT, 'oversize vendor advisory source')
    return json.loads(data)


def collect(revision, run, attempt, output, get=fetch):
    record = {'revision': revision, 'run_id': run, 'run_attempt': attempt,
              'retrieved': datetime.now(timezone.utc).isoformat(),
              'vendors': {repo: projection(get(repo)) for repo in REPOS}}
    with output.open('x') as out:
        json.dump(record, out, sort_keys=True)


if __name__ == '__main__':
    try:
        revision, run, attempt, destination = sys.argv[1:]
        require(re.fullmatch(r'[0-9a-f]{40}', revision) and all(re.fullmatch(r'[1-9][0-9]{0,19}', value)
                for value in (run, attempt)), 'invalid advisory observation context')
        collect(revision, run, attempt, Path(destination))
    except (ValueError, KeyError, TypeError, OSError) as exc:
        raise SystemExit(f'Build runtime advisory acquisition failed ({type(exc).__name__})') from None
