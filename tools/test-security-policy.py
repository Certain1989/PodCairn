#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Synthetic exact decision and freshness controls (no approvals are created)."""
import copy
import datetime as dt
import unittest
import security_policy as policy

NOW = dt.datetime(2026, 12, 17, 12, tzinfo=dt.timezone.utc)
KEYS = {'closure_sha256', 'recipe_sha256', 'inputs_sha256', 'artifact_sha256'}


def stamp(days):
    return (NOW + dt.timedelta(days=days)).isoformat().replace('+00:00', 'Z')


def scope():
    return {'advisory': 'CVE-2000-0001', 'aliases': ['GO-2000-0001'], 'source': 'fixture',
            'version': '1.0-1', 'role': 'native', 'architecture': 'amd64',
            'record_sha256': 'a'*64, 'observation_sha256': 'b'*64,
            'identity': dict.fromkeys(KEYS, 'c'*64)}


def decision(kind='not-affected'):
    item = {'scope': scope(), 'classification': kind, 'reviewed_at': stamp(-2),
            'rationale': 'Synthetic independently assessed scope', 'proof_sha256': 'd'*64,
            'impact': 'limited', 'residual': None}
    if kind == 'affected-residual':
        item['residual'] = {'accepted_at': stamp(-1), 'expires_at': stamp(29),
            'initial_at': stamp(-1), 'renewal': 0,
            'maintainer': 'fixture', 'remediation': 'Synthetic fix plan',
            'controls_sha256': 'e'*64, 'combined_risk_sha256': 'f'*64, 'previous_sha256': None}
    return item


class Decisions(unittest.TestCase):
    def evaluate(self, item, actual=None, **kw):
        kw.setdefault('reviewed', {policy.fingerprint(item)})
        kw.setdefault('recheck', {'decision_sha256': policy.fingerprint(item), 'checked_at': stamp(-1)})
        return policy.decision_current(item, scope() if actual is None else actual, KEYS, NOW, **kw)

    def test_scoped_classes(self):
        for kind in ('fixed', 'not-affected', 'nonsecurity-hardening'):
            self.assertTrue(self.evaluate(decision(kind)))
        for kind in ('under-investigation', 'blocking', 'affected-residual'):
            self.assertFalse(self.evaluate(decision(kind)))
        with self.assertRaises(ValueError):
            self.evaluate(decision('experiment-only'))

    def test_scope_and_alias_invalidation(self):
        item = decision()
        for key, value in [('advisory', 'CVE-2000-0002'), ('aliases', []), ('source', 'other'),
                           ('version', '1.0-2'), ('role', 'go'), ('architecture', 'arm64'),
                           ('record_sha256', '1'*64), ('observation_sha256', '2'*64)]:
            self.assertFalse(self.evaluate(item, dict(scope(), **{key: value})))
        for key in KEYS:
            other = scope(); other['identity'][key] = '3'*64
            self.assertFalse(self.evaluate(item, other))
        other = scope(); other['identity'].pop('closure_sha256')
        with self.assertRaises(ValueError): self.evaluate(item, other)
        with self.assertRaises(ValueError): self.evaluate(item, dict(scope(), version='*'))
        with self.assertRaises(ValueError): policy.index_scopes([scope(), scope()], KEYS)
        other = dict(scope(), advisory='GO-2000-0001', aliases=[])
        with self.assertRaises(ValueError): policy.index_scopes([scope(), other], KEYS)

    def test_unreviewed_stale_and_hard_stops(self):
        item = decision()
        self.assertFalse(self.evaluate(item, reviewed=set()))
        self.assertFalse(self.evaluate(item, invalidated={policy.fingerprint(item)}))
        self.assertFalse(self.evaluate(item, hard_stop=True))
        self.assertFalse(self.evaluate(item, supported=False))
        for value in ('unknown', 'material'):
            self.assertFalse(self.evaluate(dict(item, impact=value)))
        for days in (-91, 1):
            self.assertFalse(self.evaluate(dict(item, reviewed_at=stamp(days))))
        with self.assertRaises(ValueError): self.evaluate(dict(item, reviewed_at='yesterday'))
        with self.assertRaises(ValueError): policy.decision_current(item, scope(), KEYS, NOW.replace(tzinfo=None), reviewed=set())

    def test_individual_owner_authority_and_expiry(self):
        item = decision('affected-residual')
        self.assertFalse(self.evaluate(item, owner_approved={'0'*64}))
        self.assertFalse(self.evaluate(item, owner_approved={policy.fingerprint(item)}, recheck=None))
        self.assertTrue(self.evaluate(item, owner_approved={policy.fingerprint(item)}, recheck={'decision_sha256': policy.fingerprint(item), 'checked_at': stamp(0)}))
        self.assertTrue(self.evaluate(item, owner_approved={policy.fingerprint(item)}))
        self.assertFalse(self.evaluate(item, owner_approved={policy.fingerprint(item)}, safe_fix_available=True))
        self.assertFalse(self.evaluate(item, owner_approved={policy.fingerprint(item)}, hard_stop=True))
        old = copy.deepcopy(item); old['residual']['expires_at'] = stamp(0)
        self.assertFalse(self.evaluate(old, owner_approved={policy.fingerprint(old)}))
        stale = copy.deepcopy(item); stale['reviewed_at'] = stamp(-15); stale['residual'].update(initial_at=stamp(-10), accepted_at=stamp(-10), expires_at=stamp(20))
        self.assertFalse(self.evaluate(stale, owner_approved={policy.fingerprint(stale)}, recheck={'decision_sha256': policy.fingerprint(stale), 'checked_at': stamp(-8)}))
        for key, value in [('expires_at', stamp(30)), ('renewal', 2), ('initial_at', stamp(-2))]:
            bad = copy.deepcopy(item); bad['residual'][key] = value
            with self.assertRaises(ValueError): self.evaluate(bad, owner_approved={policy.fingerprint(bad)})
        initial = decision('affected-residual'); initial['reviewed_at'] = stamp(-32)
        initial['residual'].update(initial_at=stamp(-31), accepted_at=stamp(-31), expires_at=stamp(-1))
        renewed = copy.deepcopy(item); renewed['residual'].update(initial_at=stamp(-31), accepted_at=stamp(-1), renewal=1,
                                                                  previous_sha256=policy.fingerprint(initial))
        approved = {policy.fingerprint(initial), policy.fingerprint(renewed)}
        self.assertTrue(self.evaluate(renewed, owner_approved=approved, reviewed=approved, prior=initial, prior_recheck={'decision_sha256': policy.fingerprint(initial), 'checked_at': stamp(-2)}))
        with self.assertRaises(ValueError): self.evaluate(renewed, owner_approved={policy.fingerprint(renewed)})
        self.assertFalse(self.evaluate(renewed, owner_approved={policy.fingerprint(initial)}, reviewed=approved, prior=initial, prior_recheck={'decision_sha256': policy.fingerprint(initial), 'checked_at': stamp(-2)}))
        bad = copy.deepcopy(renewed); bad['residual']['initial_at'] = stamp(-32)
        with self.assertRaises(ValueError): self.evaluate(bad, owner_approved={policy.fingerprint(bad)})

    def test_advisory_source_coverage_and_release_comparison(self):
        old = {'vendor': {'raw_sha256': 'a'*64, 'content_sha256': 'b'*64, 'retrieved_at': stamp(-6)}}
        fresh = {'vendor': dict(old['vendor'], raw_sha256='c'*64, retrieved_at=stamp(0))}
        self.assertTrue(policy.current_sources(old, {'vendor'}, NOW))
        self.assertTrue(policy.current_sources(fresh, {'vendor'}, NOW, release=True, previous=old))
        with self.assertRaises(ValueError): policy.current_sources(old, {'vendor', 'scanner'}, NOW)
        for days in (-8, 1):
            bad = {'vendor': dict(old['vendor'], retrieved_at=stamp(days))}
            with self.assertRaises(ValueError): policy.current_sources(bad, {'vendor'}, NOW)
        with self.assertRaises(ValueError): policy.current_sources(old, {'vendor'}, NOW, release=True, previous=old)
        bad = {'vendor': dict(fresh['vendor'], content_sha256='d'*64)}
        with self.assertRaises(ValueError): policy.current_sources(bad, {'vendor'}, NOW, release=True, previous=old)


if __name__ == '__main__':
    unittest.main()
