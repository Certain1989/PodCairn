#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic local checks for build runtime advisory acquisition."""
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import os
from pathlib import Path
import runpy
import threading
import unittest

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

    def test_default_endpoint_is_fixed(self):
        self.assertEqual(A['API'], 'https://api.github.com')


if __name__ == '__main__':
    unittest.main()
