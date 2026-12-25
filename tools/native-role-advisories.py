#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Capture stable fingerprints of the normal build runtime's vendor advisories.

Ordinary pull request and push validation fails closed on any advisory the
role review does not list. Scheduled, dispatched and release runs also hold
on changed or withdrawn advisory content and on an expired review, so
upstream edits are swept there rather than blocking unrelated changes.
"""
from datetime import datetime, timedelta, timezone
import hashlib
import http.client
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


MAX_PAGES = 10


def projection(rows):
    require(type(rows) is list and len(rows) < 100 * MAX_PAGES, 'incomplete vendor advisory inventory')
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


def next_page(link, current, api):
    """The rel="next" target, only on the same fixed advisory endpoint."""
    for part in link.split(','):
        target, _, params = part.strip().partition(';')
        if re.search(r'(^|;)\s*rel="next"\s*(;|$)', params) and target.startswith('<') and target.endswith('>'):
            url = target[1:-1]
            require(url.startswith(current.split('?', 1)[0] + '?') and url.startswith(api + '/repos/'),
                    'unexpected vendor advisory page')
            return url
    return None


def fetch(repo, *, attempts=2, pause=10, api=API, opener=OPENER):
    url = f'{api}/repos/{repo}/security-advisories?state=published&per_page=100'
    rows = []
    for _ in range(MAX_PAGES):
        page, url = fetch_page(url, attempts=attempts, pause=pause, api=api, opener=opener)
        require(type(page) is list, 'invalid vendor advisory page')
        rows.extend(page)
        if url is None:
            return rows
    raise ValueError('vendor advisory inventory exceeds the page bound')


def fetch_page(url, *, attempts, pause, api, opener):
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
                require(response.geturl() == url, 'unexpected vendor advisory redirect')
                following = next_page(response.headers.get('Link', ''), url, api)
                data = response.read(LIMIT+1)
                if len(data) <= LIMIT and response.length:  # a bounded read does not report a cut
                    raise http.client.IncompleteRead(data, response.length)
            break
        except urllib.error.HTTPError as exc:
            if 300 <= exc.code < 400 or attempt + 1 == attempts or exc.code not in (403, 429, 500, 502, 503, 504):
                raise SystemExit(f'Build runtime advisory acquisition failed (HTTP {exc.code})') from None
            time.sleep(pause)
        except (OSError, http.client.HTTPException):  # no connection, a stalled or a broken transfer
            if attempt + 1 == attempts:
                raise SystemExit('Build runtime advisory acquisition failed (connection)') from None
            time.sleep(pause)
    require(len(data) <= LIMIT, 'oversize vendor advisory source')
    return json.loads(data), following


REVIEW = Path(__file__).with_name('build-runtime-review.json')
REVIEW_DAYS = 90


def unreviewed(vendors, review):
    """Name every observed advisory whose content the role review does not cover.

    A new, changed or withdrawn advisory is never folded into a new baseline
    by a green run; it needs a recorded build-only role assessment first.
    """
    reviewed = {repo: entry.get('advisories', {}) for repo, entry in review.get('vendors', {}).items()}
    require(set(reviewed) == set(REPOS) == set(vendors), 'build runtime review vendor scope differs')
    return sorted((repo, ident) for repo in REPOS
                  for ident in set(vendors[repo]) | set(reviewed[repo])
                  if vendors[repo].get(ident) != reviewed[repo].get(ident))


def check_review(vendors, review, now, rows=None, sweep=True):
    """Hold on unreviewed advisories; a sweep also holds on drift and expiry."""
    reviewed = datetime.fromisoformat(review['reviewed'])
    require(reviewed.tzinfo is not None and timedelta(0) <= now - reviewed, 'build runtime role review is future-dated')
    expired = now - reviewed > timedelta(days=REVIEW_DAYS)
    changed = unreviewed(vendors, review)
    if not sweep:
        known = {repo: set(review['vendors'][repo].get('advisories', {})) for repo in REPOS}
        drift = [item for item in changed if item[1] in known[item[0]]]
        changed = [item for item in changed if item[1] not in known[item[0]]]
        for repo, ident in drift:
            print('build-runtime-advisory-drift (scheduled sweep reviews it):', repo, ident)
        if expired:
            print('build-runtime-role-review-due: the scheduled sweep requires a renewed review')
    else:
        require(not expired, 'build runtime role review expired')
    if changed:
        details = {(repo, row['ghsa_id']): row for repo in REPOS for row in (rows or {}).get(repo, [])}
        for repo, ident in changed:
            row = details.get((repo, ident), {})
            fields = [str(row.get(key) or '-') for key in ('cve_id', 'severity', 'updated_at')]
            print('unreviewed-build-runtime-advisory:', repo, ident, vendors[repo].get(ident, 'withdrawn'), *fields)
        raise ValueError('build runtime advisories changed since the recorded role review')


def collect(revision, run, attempt, output, get=fetch, review=None, sweep=True):
    rows = {repo: get(repo) for repo in REPOS}
    now = datetime.now(timezone.utc)
    record = {'revision': revision, 'run_id': run, 'run_attempt': attempt, 'retrieved': now.isoformat(),
              'vendors': {repo: projection(rows[repo]) for repo in REPOS}}
    check_review(record['vendors'], review if review is not None else json.loads(REVIEW.read_bytes()), now, rows,
                 sweep=sweep)
    with output.open('x') as out:
        json.dump(record, out, sort_keys=True)


if __name__ == '__main__':
    try:
        args = sys.argv[1:]
        sweep = args[:1] != ['--ordinary']
        revision, run, attempt, destination = args if sweep else args[1:]
        require(re.fullmatch(r'[0-9a-f]{40}', revision) and all(re.fullmatch(r'[1-9][0-9]{0,19}', value)
                for value in (run, attempt)), 'invalid advisory observation context')
        collect(revision, run, attempt, Path(destination), sweep=sweep)
    except ValueError as exc:
        raise SystemExit(f'Build runtime advisory acquisition refused: {exc}') from None
    except (KeyError, TypeError, OSError) as exc:
        raise SystemExit(f'Build runtime advisory acquisition failed ({type(exc).__name__})') from None
