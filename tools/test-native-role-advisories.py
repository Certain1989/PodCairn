#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic local checks for build runtime advisory acquisition."""
import contextlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import io
import json
import os
from pathlib import Path
import runpy
import threading
import unittest
from urllib.parse import parse_qs, urlsplit

A = runpy.run_path(str(Path(__file__).with_name('native-role-advisories.py')))
SEEN = []


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_GET(self):
        SEEN.append((self.server.name, self.path, self.headers.get('Authorization')))
        if self.server.name == 'origin' and self.path.startswith('/repos/redirect/'):
            self.send_response(302)
            self.send_header('Location', f'http://127.0.0.1:{FOREIGN.server_port}/collect')
            self.end_headers()
        elif self.server.name == 'origin' and self.path.startswith('/repos/paged/'):
            page = int(parse_qs(urlsplit(self.path).query).get('page', ['1'])[0])
            body = json.dumps([{'ghsa_id': f'GHSA-{page:04d}-{n:04d}-aaaa'} for n in range(100 if page < 3 else 7)]).encode()
            self.send_response(200)
            if page < 3:
                self.send_header('Link', f'<{API}/repos/paged/name/security-advisories?state=published&per_page=100&page={page + 1}>; rel="next"')
            self.send_header('Content-Length', str(len(body)))
            self.end_headers()
            self.wfile.write(body)
        elif self.server.name == 'origin' and self.path.startswith('/repos/escape/'):
            body = b'[]'
            self.send_response(200)
            self.send_header('Link', f'<http://127.0.0.1:{FOREIGN.server_port}/collect?page=2>; rel="next"')
            self.send_header('Content-Length', str(len(body)))
            self.end_headers()
            self.wfile.write(body)
        elif self.server.name == 'origin' and self.path.startswith('/repos/broken/'):
            # Fewer bytes than announced: the first time, or every time.
            whole = len(SEEN) > 1 and 'broken/once' in self.path
            self.send_response(200)
            self.send_header('Content-Length', '2')
            self.end_headers()
            self.wfile.write(b'[]' if whole else b'[')
        elif self.server.name == 'origin' and self.path.startswith('/repos/limited/'):
            self.send_response(429)
            self.end_headers()
        else:
            body = b'[]'
            self.send_response(200)
            self.send_header('Content-Length', str(len(body)))
            self.end_headers()
            self.wfile.write(body)


def serve(name):
    server = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
    server.name = name
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server


ORIGIN, FOREIGN = serve('origin'), serve('foreign')
API = f'http://127.0.0.1:{ORIGIN.server_port}'


class Fetch(unittest.TestCase):
    def setUp(self):
        SEEN.clear()
        os.environ['GH_TOKEN'] = 'synthetic-placeholder'

    def tearDown(self):
        os.environ.pop('GH_TOKEN', None)

    def test_exact_endpoint_carries_token(self):
        self.assertEqual(A['fetch']('owner/name', api=API), [])
        self.assertEqual(SEEN, [('origin', '/repos/owner/name/security-advisories?state=published&per_page=100',
                                 'Bearer synthetic-placeholder')])

    def test_redirect_is_refused_without_forwarding(self):
        with self.assertRaisesRegex(SystemExit, r'HTTP 302'):
            A['fetch']('redirect/name', api=API, pause=0)
        self.assertEqual([name for name, _, _ in SEEN], ['origin'])

    def test_rate_limit_retries_once_then_fails_closed(self):
        with self.assertRaisesRegex(SystemExit, r'HTTP 429'):
            A['fetch']('limited/name', api=API, pause=0)
        self.assertEqual(len(SEEN), 2)

    def test_broken_transfer_retries_once_then_fails_closed(self):
        self.assertEqual(A['fetch']('broken/once', api=API, pause=0), [])
        self.assertEqual(len(SEEN), 2)
        SEEN.clear()
        with self.assertRaisesRegex(SystemExit, 'connection'):
            A['fetch']('broken/always', api=API, pause=0)
        self.assertEqual(len(SEEN), 2)

    def test_follows_every_page(self):
        rows = A['fetch']('paged/name', api=API)
        self.assertEqual(len(rows), 207)
        self.assertEqual(len({row['ghsa_id'] for row in rows}), 207)
        self.assertEqual(len(SEEN), 3)

    def test_next_page_must_stay_on_the_endpoint(self):
        with self.assertRaisesRegex(ValueError, 'unexpected vendor advisory page'):
            A['fetch']('escape/name', api=API)
        self.assertEqual([name for name, _, _ in SEEN], ['origin'])

    def test_default_endpoint_is_fixed(self):
        self.assertEqual(A['API'], 'https://api.github.com')


class Review(unittest.TestCase):
    NOW = A['datetime'](2026, 12, 20, tzinfo=A['timezone'].utc)

    def review(self, advisories=None, reviewed='2026-12-18T00:00:00+00:00'):
        vendors = {repo: {'rationale': 'synthetic', 'advisories': {}} for repo in A['REPOS']}
        for repo, values in (advisories or {}).items():
            vendors[repo]['advisories'] = dict(values)
        return {'reviewed': reviewed, 'vendors': vendors}

    def observed(self, **extra):
        vendors = {repo: {} for repo in A['REPOS']}
        vendors.update(extra)
        return vendors

    def test_reviewed_observations_pass(self):
        moby = {'GHSA-aaaa-bbbb-cccc': '1' * 64}
        A['check_review'](self.observed(**{'moby/moby': moby}), self.review({'moby/moby': moby}), self.NOW)

    def test_new_changed_and_withdrawn_advisories_hold(self):
        base = {'GHSA-aaaa-bbbb-cccc': '1' * 64}
        for observed in ({**base, 'GHSA-dddd-eeee-ffff': '2' * 64}, {'GHSA-aaaa-bbbb-cccc': '3' * 64}, {}):
            with self.subTest(observed=observed), self.assertRaisesRegex(ValueError, 'changed since the recorded role review'), \
                    contextlib.redirect_stdout(io.StringIO()):
                A['check_review'](self.observed(**{'moby/moby': observed}), self.review({'moby/moby': base}), self.NOW)

    def test_ordinary_validation_holds_only_on_unreviewed_advisories(self):
        base = {'GHSA-aaaa-bbbb-cccc': '1' * 64}
        old = '2026-08-01T00:00:00+00:00'
        with contextlib.redirect_stdout(io.StringIO()) as out:
            # Changed or withdrawn content and an overdue review are swept on schedule.
            for observed in ({'GHSA-aaaa-bbbb-cccc': '3' * 64}, {}):
                A['check_review'](self.observed(**{'moby/moby': observed}),
                                  self.review({'moby/moby': base}, reviewed=old), self.NOW, sweep=False)
        self.assertIn('scheduled sweep', out.getvalue())
        with self.assertRaisesRegex(ValueError, 'changed since the recorded role review'), \
                contextlib.redirect_stdout(io.StringIO()):
            A['check_review'](self.observed(**{'moby/moby': {**base, 'GHSA-dddd-eeee-ffff': '2' * 64}}),
                              self.review({'moby/moby': base}), self.NOW, sweep=False)
        with self.assertRaisesRegex(ValueError, 'future-dated'):
            A['check_review'](self.observed(), self.review(reviewed='2027-01-01T00:00:00+00:00'), self.NOW, sweep=False)

    def test_expired_review_and_vendor_scope_hold(self):
        with self.assertRaisesRegex(ValueError, 'expired'):
            A['check_review'](self.observed(), self.review(reviewed='2026-09-01T00:00:00+00:00'), self.NOW)
        partial = self.review(); partial['vendors'].pop('moby/moby')
        with self.assertRaisesRegex(ValueError, 'vendor scope'):
            A['check_review'](self.observed(), partial, self.NOW)

    def test_tracked_review_is_complete(self):
        review = json.loads(A['REVIEW'].read_bytes())
        self.assertEqual(review['classification'], 'build-only monitored')
        self.assertEqual(set(review['vendors']), set(A['REPOS']))
        for entry in review['vendors'].values():
            self.assertTrue(entry['rationale'])
        self.assertTrue(review['role'] and review['controls'] and review['triggers'])


if __name__ == '__main__':
    unittest.main()
