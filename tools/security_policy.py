#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Exact-scope advisory decisions; evidence producers retain their raw reports.

This module validates decisions, not the truth of a review or a scanner result.
Callers must authenticate evidence and approval identities independently. In
particular a digest calculated from an untrusted decision is not approval.
Experiment permission is deliberately not a decision or a production status.
"""
import datetime as dt
import hashlib
import json
import re

DIGEST = re.compile(r'[0-9a-f]{64}\Z')
ADVISORY = re.compile(r'(?:CVE-\d{4}-\d{4,}|GO-\d{4}-\d+|GHSA-[a-z0-9]{4}-[a-z0-9]{4}-[a-z0-9]{4}|TEMP-\d+-[A-Fa-f0-9]+)\Z')
TOKEN = re.compile(r'[A-Za-z0-9][A-Za-z0-9_./:+~@\-]{0,255}\Z')
ROLES = {'native', 'go', 'linked', 'application', 'executor', 'builder', 'runtime', 'host'}
ARCHES = {'amd64', 'arm64'}
CLASSES = {'under-investigation', 'fixed', 'not-affected', 'nonsecurity-hardening', 'affected-residual', 'blocking'}
SCOPE_FIELDS = {'advisory', 'aliases', 'source', 'version', 'role', 'architecture',
                'record_sha256', 'observation_sha256', 'identity'}
DECISION_FIELDS = {'scope', 'classification', 'reviewed_at', 'rationale', 'proof_sha256',
                   'impact', 'residual'}
RESIDUAL_FIELDS = {'accepted_at', 'expires_at', 'initial_at', 'renewal',
                   'maintainer', 'remediation', 'controls_sha256', 'combined_risk_sha256', 'previous_sha256'}


def require(ok, message):
    if not ok:
        raise ValueError(message)


def fingerprint(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, separators=(',', ':'),
                                     ensure_ascii=True, allow_nan=False).encode()).hexdigest()


def digest(value):
    return type(value) is str and DIGEST.fullmatch(value) is not None


def token(value):
    return type(value) is str and TOKEN.fullmatch(value) is not None


def text(value):
    return type(value) is str and 0 < len(value) <= 4096 and bool(value.strip())


def timestamp(value):
    require(type(value) is str and re.fullmatch(r'20\d\d-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,6})?Z', value),
            'invalid security evidence timestamp')
    return dt.datetime.fromisoformat(value)


def clock(now):
    require(isinstance(now, dt.datetime) and now.tzinfo is not None and now.utcoffset() == dt.timedelta(0),
            'security evidence clock must be UTC')
    return now


def age_at_most(value, now, days):
    age = clock(now) - timestamp(value)
    return dt.timedelta(0) <= age <= dt.timedelta(days=days)


def validate_scope(scope, required_identity):
    require(type(scope) is dict and set(scope) == SCOPE_FIELDS and
            type(scope['advisory']) is str and ADVISORY.fullmatch(scope['advisory']) and
            type(scope['aliases']) is list and len(scope['aliases']) <= 128 and
            all(type(x) is str and ADVISORY.fullmatch(x) for x in scope['aliases']) and
            scope['aliases'] == sorted(set(scope['aliases'])) and scope['advisory'] not in scope['aliases'] and
            token(scope['source']) and token(scope['version']) and scope['role'] in ROLES and
            scope['architecture'] in ARCHES and digest(scope['record_sha256']) and
            digest(scope['observation_sha256']) and type(scope['identity']) is dict and
            bool(required_identity) and set(scope['identity']) == set(required_identity) and
            all(digest(x) for x in scope['identity'].values()), 'invalid exact advisory scope')
    return scope


def scope_key(scope):
    return tuple(scope[k] for k in ('source', 'version', 'role', 'architecture'))


def index_scopes(scopes, required_identity):
    """Reject duplicate/alias-overlap, even when evidence hashes differ."""
    index = {}
    for scope in scopes:
        validate_scope(scope, required_identity)
        for ident in [scope['advisory'], *scope['aliases']]:
            key = (*scope_key(scope), ident)
            require(key not in index, 'duplicate or overlapping advisory scope')
            index[key] = scope
    return index


def current_sources(sources, required, now, *, release=False, previous=None):
    """Validate already authenticated source receipts, not source acquisition.

    content_sha256 is the caller's verified canonical relevant-content projection.
    raw_sha256 identifies complete retained source bytes. Freshness is of the
    retrieval, not publication time of an unchanged authoritative advisory.
    """
    require(type(sources) is dict and set(sources) == set(required) and bool(required),
            'missing or unexpected advisory source coverage')
    for name, row in sources.items():
        require(token(name) and type(row) is dict and
                set(row) == {'raw_sha256', 'content_sha256', 'retrieved_at'} and
                digest(row['raw_sha256']) and digest(row['content_sha256']) and
                age_at_most(row['retrieved_at'], now, 1 if release else 7),
                'stale, future or invalid advisory source receipt')
    if release:
        require(previous is not None, 'release requires qualified advisory comparison')
        current_sources(previous, required, now)
        require(all(sources[name]['content_sha256'] == previous[name]['content_sha256'] and
                    timestamp(sources[name]['retrieved_at']) >= timestamp(previous[name]['retrieved_at'])
                    for name in required), 'advisory content changed; fresh qualification required')
    return True


def decision_current(decision, actual, required_identity, now, *, reviewed,
                     owner_approved=frozenset(), invalidated=frozenset(), hard_stop=False,
                     safe_fix_available=False, supported=True, prior=None, recheck=None, prior_recheck=None):
    """Return False for a non-admitting decision; malformed records raise.

    reviewed and owner_approved contain authenticated canonical decision digests
    supplied by a trusted caller, not by the decision itself. No authority is
    inferred from a name, reason, signature on input bytes or severity score.
    All relevant support/exposure/control/combined-risk facts are verified by
    that caller; uncertain or incomplete facts must be presented as a hard stop.
    """
    clock(now)
    validate_scope(actual, required_identity)
    require(type(decision) is dict and set(decision) == DECISION_FIELDS and
            decision['classification'] in CLASSES and text(decision['rationale']) and
            digest(decision['proof_sha256']) and decision['impact'] in {'none', 'limited', 'material', 'unknown'},
            'invalid advisory decision')
    validate_scope(decision['scope'], required_identity)
    timestamp(decision['reviewed_at'])
    cls = decision['classification']
    require((cls == 'affected-residual') == (decision['residual'] is not None),
            'unexpected residual risk authority')
    ident = fingerprint(decision)
    if (hard_stop or not supported or ident in invalidated or decision['scope'] != actual or
            cls in {'under-investigation', 'blocking'} or decision['impact'] in {'material', 'unknown'} or
            ident not in reviewed or not age_at_most(decision['reviewed_at'], now, 90)):
        return False
    if cls != 'affected-residual':
        return True
    r = decision['residual']
    require(type(r) is dict and set(r) == RESIDUAL_FIELDS and type(r['renewal']) is int and r['renewal'] in (0, 1) and
            token(r['maintainer']) and text(r['remediation']) and digest(r['controls_sha256']) and
            digest(r['combined_risk_sha256']), 'invalid residual risk scope')
    initial, accepted, expires = (timestamp(r[k]) for k in ('initial_at', 'accepted_at', 'expires_at'))
    # Weekly rechecks are separate current evidence, not a new owner approval.
    # The caller authenticates the recheck from the current verified scope.
    if recheck is None:
        return False
    require(type(recheck) is dict and set(recheck) == {'decision_sha256', 'checked_at'} and
            recheck['decision_sha256'] == ident, 'residual recheck identity mismatch')
    checked = timestamp(recheck['checked_at'])
    reviewed_at = timestamp(decision['reviewed_at'])
    require(initial <= accepted <= checked <= clock(now) and reviewed_at <= accepted < expires and
            expires - accepted <= dt.timedelta(days=30) and expires - initial <= dt.timedelta(days=60) and
            ((r['renewal'] == 0 and initial == accepted) or
             (r['renewal'] == 1 and initial < accepted <= initial + dt.timedelta(days=30))),
            'invalid residual risk chronology')
    if r['renewal'] == 0:
        require(r['previous_sha256'] is None, 'initial acceptance has predecessor')
    else:
        require(digest(r['previous_sha256']) and type(prior) is dict and
                fingerprint(prior) == r['previous_sha256'] and
                r['previous_sha256'] in owner_approved and r['previous_sha256'] in reviewed and
                r['previous_sha256'] not in invalidated and prior['scope'] == actual and
                prior['classification'] == 'affected-residual' and prior['residual']['renewal'] == 0 and
                prior['residual']['initial_at'] == r['initial_at'] and
                timestamp(prior['residual']['expires_at']) >= accepted,
                'renewal lacks exact approved initial acceptance')
        # Validate the initial acceptance at its last instant of authority (or
        # at renewal, if earlier). It must not be a fabricated/renewed row.
        previous_time = min(accepted, timestamp(prior['residual']['expires_at']) - dt.timedelta(microseconds=1))
        require(decision_current(prior, actual, required_identity, previous_time,
                                 reviewed=reviewed, owner_approved=owner_approved,
                                 invalidated=invalidated, hard_stop=hard_stop,
                                 safe_fix_available=safe_fix_available, supported=supported, recheck=prior_recheck),
                'invalid initial residual acceptance')
    return (decision['impact'] == 'limited' and ident in owner_approved and not safe_fix_available and
            now < expires and now - checked <= dt.timedelta(days=7))


# The maintained build-only baseline is an explicit supply-chain trust
# assumption. Its monitored decisions are intentionally not members of
# CLASSES, and never enter decision_current's deployed/release decision lane.
BUILD_ONLY_ROLES = {'native', 'go', 'builder', 'executor', 'host'}
MONITORED_FIELDS = {'scope', 'classification', 'finding_state', 'reviewed_at',
                    'rationale', 'origin', 'controls_sha256', 'impact', 'update_trigger'}


def build_only_current(decision, actual, required_identity, now, *, assessed,
                       supported, origin_verified, build_only, controls_verified,
                       material_risk, safe_fix_available=False, invalidated=frozenset()):
    """Check a maintained, assessed normal build-only observation.

    This is not a fixed/not-affected classification or residual-risk waiver.
    The trusted caller establishes actual role, origin, findings, controls and
    material exposure from current evidence. A project-selected input with
    missing authenticity, any uncertain material impact, or deployed/linked
    component cannot be admitted by this function. Independent final review
    remains separate; no per-observation owner approval is inferred or needed.
    """
    clock(now)
    validate_scope(actual, required_identity)
    require(type(decision) is dict and set(decision) == MONITORED_FIELDS and
            decision['classification'] == 'build-only-monitored' and
            decision['finding_state'] in {'affected', 'unconfirmed'} and
            text(decision['rationale']) and text(decision['origin']) and
            digest(decision['controls_sha256']) and text(decision['update_trigger']) and
            decision['impact'] in {'none', 'limited', 'material', 'unknown'},
            'invalid monitored build-only decision')
    validate_scope(decision['scope'], required_identity)
    require(all(type(x) is bool for x in (supported, origin_verified, build_only, controls_verified,
                                          material_risk, safe_fix_available)),
            'incomplete verified build-only facts')
    timestamp(decision['reviewed_at'])
    ident = fingerprint(decision)
    return (actual['role'] in BUILD_ONLY_ROLES and decision['scope'] == actual and
            ident in assessed and ident not in invalidated and
            age_at_most(decision['reviewed_at'], now, 7) and supported and origin_verified and
            build_only and controls_verified and not material_risk and not safe_fix_available and
            decision['impact'] in {'none', 'limited'})
