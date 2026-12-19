#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Exercise actual release preparation against fixed native producer artifacts.

Remote Git/Actions, advisory retrieval and the detached Debian source archive
verifier (tested separately) are replaced by local fixtures. Synthetic pins in
a disposable copy stand for reviewed upstream material; the direct OCI, scan,
SBOM, runtime source, FFmpeg and Debian advisory checks still execute.
"""
import contextlib
import datetime as dt
import gzip
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
import tempfile
import unittest
import zipfile

HERE = Path(__file__).resolve().parent
REV = '1' * 40
REPO = 'Certain1989/PodCairn'
ORIGIN = 'https://github.com/' + REPO
TAG = 'v1.2.3'
RUN = '123'
ATTEMPT = '1'
ARCHES = ('amd64', 'arm64')
GLIBC, GCC = '2.41-12', '14.2.0-19'


def load(path):
    spec = importlib.util.spec_from_file_location(path.stem, path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def sha(data):
    return hashlib.sha256(data).hexdigest()


def replace(path, old, new):
    text = path.read_text()
    if old not in text:
        raise ValueError('synthetic fixture pin not found')
    path.write_text(text.replace(old, new))


def stamp(when):
    return when.isoformat().replace('+00:00', 'Z')


def replace_function(path, start, end, replacement):
    """Substitute one named external boundary in the disposable checkout."""
    text = path.read_text()
    first = text.index(start)
    last = text.index(end, first)
    path.write_text(text[:first] + replacement + text[last:])


# Exact detached Debian source verification has its own archive and closure
# tests. Here a bounded synthetic package stands in for the multi-gigabyte
# Debian source closure; every release consumer still calls this interface.
DETACHED_SOURCE = '''def verify_detached_source(path, decoder_digest, arch, archive_digest, *, selected=None):
    import gzip, io
    raw = path.read_bytes()
    require(hashlib.sha256(raw).hexdigest() == archive_digest and arch in ('amd64', 'arm64'),
            'source archive differs from producer receipt')
    with tarfile.open(fileobj=io.BytesIO(gzip.decompress(raw)), mode='r:') as tar:
        files = {m.name: tar.extractfile(m).read() for m in tar if m.isfile()}
    require(files['binary-sha256'] == (decoder_digest + '  podcairn-ffmpeg\\n').encode(),
            'detached source belongs to another decoder')
    if selected is not None:
        require(selected.keys() <= files.keys(), 'unexpected extracted source metadata request')
        for name in selected:
            selected[name] = files[name]
    return archive_digest, {name: hashlib.sha256(data).hexdigest() for name, data in sorted(files.items())}
'''

# Only the HTTPS retrieval is replaced; tracker validation, load and the
# production advisory assessment still run on the synthetic tracker bytes.
TRACKER_FETCH = '''def fetch(destination):
    require(not destination.exists(), 'security evidence destination exists')
    destination.mkdir(mode=0o700)
    raw = destination / 'debian-tracker.json'
    raw.write_bytes((Path(os.environ['FIXTURE_REMOTE']) / 'debian-tracker.json').read_bytes())
    data = read(raw, LIMIT)
    validate_tracker(decode(data))
    record = {'url': URL, 'suite': SUITE, 'sha256': sha(data), 'bytes': len(data),
              'retrieved': dt.datetime.now(dt.timezone.utc).isoformat().replace('+00:00', 'Z')}
    with (destination / 'retrieval.json').open('x') as out:
        json.dump(record, out, sort_keys=True)
        out.write('\\n')
'''


# The stub responds only to the API operations that release preparation reads.
# No subprocess validator is mocked and no registry/release write is possible.
REMOTE = '''#!/usr/bin/env python3
import json, os, sys
from pathlib import Path
root = Path(os.environ['FIXTURE_REMOTE'])
args = sys.argv[1:]
if Path(sys.argv[0]).name == 'git':
    if args == ['rev-parse', 'HEAD']: print('1'*40)
    elif args == ['status', '--porcelain', '--untracked-files=all']: pass
    else: raise AssertionError(args)
elif Path(sys.argv[0]).name == 'curl':
    assert args[-1] == 'https://vuln.go.dev/vulndb.zip'
    Path(args[args.index('--output')+1]).write_bytes((root/'go-db.zip').read_bytes())
    print('200', end='')
else:
    assert args[:3] == ['api', '--hostname', 'github.com'], args
    path = args[-1]
    if path.endswith('/zip'):
        assert path.startswith('repos/Certain1989/PodCairn/actions/artifacts/')
        sys.stdout.buffer.write((root / (path.split('/')[-2] + '.zip')).read_bytes())
    else:
        responses = json.loads((root / 'api.json').read_text())
        sys.stdout.write(json.dumps(responses[path]))
'''


class Preparation(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.checkout = self.root / 'checkout'
        self.checkout.mkdir()
        self.tools = self.checkout / 'tools'
        shutil.copytree(HERE, self.tools, ignore=shutil.ignore_patterns('__pycache__'))
        decoder = self.tools / 'decoder'
        for name in ('LICENSE', 'THIRD_PARTY_NOTICES.md'):
            (self.checkout / name).write_bytes(b'synthetic licence or notice')
        (self.checkout / 'pkg/podcairn').mkdir(parents=True)
        (self.checkout / 'pkg/podcairn/VERSION').write_text(TAG[1:]+'\n')
        (self.checkout / 'docs/releases').mkdir(parents=True)
        (self.checkout / f'docs/releases/{TAG}.md').write_text('Synthetic release notes.\n')
        self.remote = self.root / 'remote'
        self.remote.mkdir()
        self.bin = self.root / 'bin'
        self.bin.mkdir()
        for name in ('gh', 'git', 'curl'):
            path = self.bin / name
            path.write_text(REMOTE)
            path.chmod(0o700)
        self.env = dict(os.environ, PATH=str(self.bin)+os.pathsep+os.environ['PATH'],
                        FIXTURE_REMOTE=str(self.remote), GITHUB_ACTIONS="true",
                        GITHUB_WORKFLOW_REF=f"{REPO}/.github/workflows/release.yaml@refs/heads/main",
                        GITHUB_WORKFLOW_SHA=REV, GITHUB_REPOSITORY=REPO,
                        GITHUB_REPOSITORY_ID='1476064868', GITHUB_REF='refs/heads/main',
                        GITHUB_SHA=REV, GITHUB_EVENT_NAME='workflow_dispatch',
                        GITHUB_ACTOR='Certain1989', GITHUB_TRIGGERING_ACTOR='Certain1989',
                        GITHUB_RUN_ATTEMPT=ATTEMPT)
        # The synthetic fixture uses the existing real native source recipe
        # schema and package versions, substituting only source bytes/pins.
        original = load(HERE / 'decoder/native-source.py')
        verifier = load(HERE / 'decoder/verify-artifacts.py')
        self.producer = self.root / 'producer'
        runtime = self.producer / 'runtime'
        inputs = self.producer / 'ffmpeg-inputs'
        runtime.mkdir(parents=True)
        (inputs / 'native-notices').mkdir(parents=True)
        ffmpeg = {name: b'synthetic upstream '+name.encode() for name in verifier.SOURCE}
        for name, value in ffmpeg.items():
            (inputs / name).write_bytes(value)
            replace(decoder / 'verify-artifacts.py', verifier.SOURCE[name], sha(value))
        replace(decoder / 'native-security.py', verifier.SOURCE['ffmpeg-9.1.tar.xz'],
                sha(ffmpeg['ffmpeg-9.1.tar.xz']))
        notice_pins = verifier.native_notice_pins()
        for name, pin in notice_pins.items():
            value = ('synthetic '+name).encode()
            (inputs / 'native-notices' / name).write_bytes(value)
            replace(decoder / 'native-notices.lock', pin, sha(value))
        # Build small but genuinely hashed tar/recipe inventories. Keep all
        # source validation and the corresponding-source recipe format intact.
        components = {}
        downloads = {}
        for origin, entry in original.COMPONENTS.items():
            component = dict(entry, entries=1)
            archive = io.BytesIO()
            with tarfile.open(fileobj=archive, mode='w:gz') as tar:
                for name in entry['notices']:
                    data = (inputs / 'native-notices' / (origin+'-'+name)).read_bytes()
                    member = tarfile.TarInfo(entry['root']+'/'+name)
                    member.size = len(data)
                    tar.addfile(member, io.BytesIO(data))
            upstream = archive.getvalue()
            recipe = (f"# secfixes:\n#   {entry['version']}:\n#     - CVE-2099-1234\n"
                      f"sha512sums=\"\n{hashlib.sha512(upstream).hexdigest()}  {entry['archive']}\n\"\n").encode()
            component['recipe_sha256'] = sha(recipe)
            components[origin] = component
            downloads[entry['archive']] = upstream
            downloads[entry['commit']] = recipe
        file = decoder / 'native-source.py'
        text = file.read_text()
        start, end = text.index('COMPONENTS = {'), text.index('RECIPE_LIMIT =')
        file.write_text(text[:start]+'COMPONENTS = '+repr(components)+'\n'+text[end:])
        source = load(file)
        def download(url, dest, algorithm, expected, limit):
            data = next(value for key, value in downloads.items() if hashlib.new(algorithm, value).hexdigest() == expected)
            self.assertLessEqual(len(data), limit)
            dest.write_bytes(data)
            return len(data)
        material = self.root / 'material'
        source.collect(material, download=download, components=components)
        source.pack_bundle(material, runtime / 'native-runtime-source.tar')
        native = load(decoder / 'native-evidence.py')
        now = dt.datetime.now(dt.timezone.utc)
        current = stamp(now-dt.timedelta(seconds=5))
        security = native.security
        advisory = dict(state='pending', retrieved=current, alpine_source=security.SECDB,
                        alpine_sha256='a'*64, components={})
        for origin, (version, product, upstream) in security.identities().items():
            advisory['components'][origin] = dict(version=version, cpe=f'cpe:2.3:a:{product}:{upstream}:*:*:*:*:*:*:*',
                upstream_matches=[], vendor_fixed_matches=[], upstream_fixed_matches=[], excluded_pending=[], unresolved=[])
        row = advisory['components']['ffmpeg']
        row.update(upstream_matches=sorted(set(security.FFMPEG_REVIEW['advisories']) | set(security.FFMPEG_EXCLUSIONS)),
                   upstream_fixed_matches=sorted(security.FFMPEG_REVIEW['advisories']),
                   excluded_pending=sorted(security.FFMPEG_EXCLUSIONS),
                   upstream_fix_evidence={k:v for k,v in security.FFMPEG_REVIEW.items() if k!='advisories'},
                   reviewed_record_sha256=security.FFMPEG_REVIEWED_RECORD_SHA256)
        fixture = load(decoder / 'test-native-security.py')
        advisory['observations'], pins = fixture.fixture_observations(security, security.identities(),
            {origin: entry['upstream_matches'] for origin, entry in advisory['components'].items()})
        for ident, old in security.FFMPEG_REVIEWED_RECORD_SHA256.items():
            replace(decoder / 'native-security.py', old, pins[ident])
        native = load(decoder / 'native-evidence.py')
        row['reviewed_record_sha256'] = pins
        # Replace only network retrieval in the disposable fixture checkout.
        # Production NVD pagination, advisory identity and comparison still execute.
        self.native_observations = advisory['observations']
        self.write_native_fixture(self.native_observations)
        maintenance = self.tools / 'maintenance-report.py'
        start = maintenance.read_text().index('def fetch_bytes(url):')
        end = maintenance.read_text().index('\n\ndef fetch(url):', start)
        fixture_fetch = '''def fetch_bytes(url):
    from pathlib import Path
    import os
    root = Path(os.environ['FIXTURE_REMOTE'])
    if url == 'https://secdb.alpinelinux.org/v3.24/main.json':
        return (root/'native-vendor.json').read_bytes()
    if url.startswith('https://raw.githubusercontent.com/CVEProject/cvelistV5/main/cves/'):
        return (root/url.rsplit('/',1)[1]).read_bytes()
    if url.startswith('https://services.nvd.nist.gov/rest/json/cves/2.0?'):
        query = urllib.parse.parse_qs(urllib.parse.urlsplit(url).query)
        assert query['startIndex'] == ['0']
        product = query['cpeName'][0].split(':')[4]
        return (root/('native-nvd-'+product+'.json')).read_bytes()
    raise AssertionError('unexpected fixture URL')
'''
        original_text = maintenance.read_text()
        maintenance.write_text(original_text[:start]+fixture_fetch+original_text[end:])
        native.write_json(runtime / 'native-advisories.json', advisory)
        native.record_source(runtime, REV, RUN, ATTEMPT)
        common = native.check_source(runtime, REV, RUN, ATTEMPT)
        subprocess.run([sys.executable, '-B', str(decoder/'source-artifact.py'), str(self.producer)], check=True)
        self.write_fixed_candidate(native, ffmpeg, common, security)
        now_stamp = stamp(dt.datetime.now(dt.timezone.utc)-dt.timedelta(seconds=5))
        inspection = self.root/'inspection.txt'
        with inspection.open('w') as stream, contextlib.redirect_stdout(stream):
            load(self.tools/'inspect-oci.py').inspect(self.image, self.index, REV, self.checkout, origin=ORIGIN)
        # Actual scan receipt/SBOM validators receive synthetic fresh scanner
        # output, exactly as if retrieved from the run's artifact service.
        scan_module = load(self.tools/'release-scan-evidence.py')
        sbom_module = load(self.tools/'release-sbom.py')
        scans = self.root/'scans'; scans.mkdir()
        go_db = load(self.tools/'go-vulndb.py')
        go_scope = {'stdlib': 'go1.27.5', 'toolchain': 'go1.27.5', 'github.com/Certain1989/PodCairn': '(devel)'}
        ident = 'GO-2020-9999'
        db_data = {'index/db.json': {'modified': current},
                   'index/vulns.json': [{'id': ident, 'modified': current}],
                   'index/modules.json': [{'path': 'stdlib', 'vulns': [{'id': ident, 'modified': current}]}],
                   f'ID/{ident}.json': {'id': ident, 'modified': current,
                       'affected': [{'package': {'ecosystem': 'Go', 'name': 'stdlib'}}]}}
        self.go_db_data = db_data
        def write_go_fixture(values):
            with zipfile.ZipFile(self.remote/'go-db.zip', 'w') as archive:
                for name, value in values.items():
                    archive.writestr(name, json.dumps(value))
        self.write_go_fixture = write_go_fixture
        write_go_fixture(db_data)
        db_root = self.root/'go-fixture'; db_root.mkdir(); (db_root/'db').mkdir()
        go_db.unpack(self.remote/'go-db.zip', db_root/'db', now)
        go_projection = go_db.relevant_projection(db_root, go_scope)
        binaries = scan_module.binaries(inspection)
        for arch in ARCHES:
            root = self.producers[arch]['materials']['native_root']
            receipt = dict(architecture=arch, revision=REV, index=self.index, archive_sha256=self.archive,
                binary_sha256=binaries[arch], run_id=RUN, run_attempt=ATTEMPT, go_db_modified=current,
                go_db_retrieved=current, go_db_source='https://vuln.go.dev/vulndb.zip', go_db_sha256=sha((self.remote/'go-db.zip').read_bytes()),
                go_module_scope=go_scope, go_relevant_sha256=go_projection,
                go_scan_completed=current, scan_completed=current, go_scanner='v1.10.0', image_scanner='v0.77.0',
                candidate_builder=root[7:], native_builder=root[7:], builder_config=root,
                trivy=dict(source=scan_module.trivy_evidence.SOURCE, sha256='3'*64, metadata_sha256='4'*64,
                    updated=stamp(now-dt.timedelta(minutes=1)), next_update=stamp(now+dt.timedelta(hours=1)),
                    downloaded=current, runtime_report_sha256='5'*64))
            native.write_json(scans/f'{arch}.json', receipt)
            native.write_json(scans/f'{arch}-native-evidence.json', self.evidence[arch])
            native.write_json(scans/f'{arch}-runtime.cdx.json', dict(bomFormat='CycloneDX', specVersion='1.6',
                metadata={'component': {'name': 'runtime'}}, components=[{'name': 'synthetic component'}]))
            sbom_module.record(scans, inspection, arch, receipt['builder_config'])
        build_role = dict(revision=REV, run_id=RUN, run_attempt=ATTEMPT, retrieved=now_stamp.replace('Z', '+00:00'),
                          vendors={repo: {} for repo in self.role_repos})
        build_role_raw = json.dumps(build_role, sort_keys=True).encode()
        self.records = []
        self.package_artifacts = {}
        self.add_zip('candidate-oci', {'podcairn.oci.tar': self.image.read_bytes()})
        self.add_zip('build-runtime-advisories', {'build-runtime-advisories.json': build_role_raw})
        for arch in ARCHES:
            self.add_zip(f'scan-evidence-{arch}', {f'{arch}.json': (scans/f'{arch}.json').read_bytes()})
            self.add_zip(f'sbom-evidence-{arch}', {f'{arch}-sboms.json': (scans/f'{arch}-sboms.json').read_bytes()})
            self.package_artifacts[arch] = self.add_zip(f'native-ffmpeg-source-{arch}', {'ffmpeg-source.tar.gz': self.packages[arch]})
        self.source_members = {p.relative_to(self.producer).as_posix(): p.read_bytes() for p in self.producer.rglob('*') if p.is_file()}
        self.assertEqual(len(self.source_members), 12)
        self.source_artifact = self.add_zip('native-source', self.source_members)
        prepare = load(self.tools/'prepare-release.py')
        self.run_record = dict(id=123, run_attempt=1, repository={'id': prepare.REPO_ID}, head_repository={'id': prepare.REPO_ID},
            path=prepare.WORKFLOW, event='push', head_branch='main', head_sha=REV, status='completed', conclusion='success',
            run_started_at='2026-01-01T10:00:00Z', updated_at='2026-01-01T10:05:00Z')
        self.jobs = [dict(name=name, id=i+1, run_id=123, run_attempt=1, head_sha=REV, status='completed', conclusion='skipped' if name == 'weekly-security' else 'success',
                          started_at='2026-01-01T10:01:00Z', completed_at='2026-01-01T10:02:00Z') for i,name in enumerate(sorted(prepare.JOBS))]

    def write_fixed_candidate(self, native, ffmpeg, common, security):
        """Build the direct OCI candidate and fixed-native-v1 evidence that Validate publishes."""
        fixtures = __import__('runpy').run_path(str(HERE/'test-runtime-oci.py'))
        oci = fixtures['RuntimeOCI']('test_exact_repeatable_two_platforms')
        oci.setUp()
        self.addCleanup(oci.doCleanups)
        oci.assembly.update(revision=REV, run_id=RUN, run_attempt=ATTEMPT, origin=ORIGIN, version=TAG[1:])
        sample = fixtures['FIXTURES']['synthetic'](62)
        for name in ('LICENSE', 'THIRD_PARTY_NOTICES.md'):
            (self.checkout/name).write_bytes(sample['licenses/'+name])
        proof_file = self.tools/'debian-proof.py'
        proof = load(proof_file)
        for name, pin in proof.DEBIAN_NOTICES.items():
            replace(proof_file, pin, sha(sample['licenses/ffmpeg/debian-'+name]))
        oci_file = self.tools/'inspect-oci.py'
        real_oci = load(oci_file)
        for name in set(real_oci.NOTICE_HASHES) & set(proof.VERIFY['NOTICES']):
            replace(oci_file, real_oci.NOTICE_HASHES[name], sha(sample['licenses/ffmpeg/'+name]))
        replace_function(proof_file, 'def verify_detached_source(', '\n\ndef verify_source_roundtrip', DETACHED_SOURCE)
        replace_function(self.tools/'debian-security.py', 'def fetch(destination):', '\n\ndef validate_tracker', TRACKER_FETCH)
        # No published build runtime vendor advisories, under a current review.
        roles = self.tools/'native-role-advisories.py'
        replace(roles, "    url = f'{api}/repos/{repo}/security-advisories", "    return []\n    url = f'{api}/repos/{repo}/security-advisories")
        self.role_repos = load(roles).REPOS
        (self.tools/'build-runtime-review.json').write_text(json.dumps({
            'reviewed': dt.datetime.now(dt.timezone.utc).isoformat(),
            'vendors': {repo: {'rationale': 'synthetic', 'advisories': {}} for repo in self.role_repos}}))
        debian = load(self.tools/'debian-security.py')
        tracker = {f'synthetic-{i}': {} for i in range(1000)}
        for name, version in (('glibc', GLIBC), ('gcc-14', GCC)):
            tracker[name] = {'CVE-2099-0001': {'releases': {debian.SUITE: {
                'status': 'resolved', 'fixed_version': version, 'repositories': {debian.SUITE: version}}}}}
        (self.remote/'debian-tracker.json').write_text(json.dumps(tracker))
        tracker_dir = self.root/'tracker'
        debian.fetch.__globals__['os'].environ['FIXTURE_REMOTE'] = str(self.remote)
        debian.fetch(tracker_dir)
        tracker, retrieval = debian.load_tracker(tracker_dir)
        symbols = sorted({symbol for _, names, _ in security.FFMPEG_EXCLUSIONS.values() for symbol in names})
        config = ('#define CONFIG_FD_PROTOCOL 1\n#define CONFIG_NULL_MUXER 1\n'
                  '#define CONFIG_ARESAMPLE_FILTER 1\n#define CONFIG_HFLIP_FILTER 1\n'
                  + ''.join(f'#define CONFIG_{x}_FILTER 0\n' for x in symbols)).encode()
        link_map = b'libavfilter/libavfilter.a(af_aresample.o)\nlibavfilter/libavfilter.a(vf_hflip.o)\n'
        self.packages, closures, linked = {}, {}, {}
        for arch in ARCHES:
            packages = [dict(name=name, architecture=arch, version=version, source=source, source_version=version,
                             sha256=sha(name.encode()), bytes=1)
                        for name, source, version in (('libc6-dev', 'glibc', GLIBC), ('libgcc-14-dev', 'gcc-14', GCC))]
            closures[arch] = json.dumps({'architecture': arch, 'role': 'native', 'packages': packages,
                'sources': [{'name': 'glibc', 'version': GLIBC}, {'name': 'gcc-14', 'version': GCC}]}).encode()
            linked[arch] = ''.join(f"{sha(row['name'].encode())}\t/usr/lib/{row['name']}.a\t{row['name']}\t{arch}"
                                   f"\t{row['version']}\t{row['source']}\t{row['source_version']}\n" for row in packages)
            decoder = oci.producers[arch]['files']['podcairn-ffmpeg']
            members = {**ffmpeg, 'config_components.h': config, 'ffmpeg-link.map': link_map,
                       'debian/package-closure.json': closures[arch], 'debian/linked-inputs.tsv': linked[arch].encode(),
                       'binary-sha256': (decoder[7:] + '  podcairn-ffmpeg\n').encode()}
            raw = io.BytesIO()
            with tarfile.open(fileobj=raw, mode='w:', format=tarfile.USTAR_FORMAT) as tar:
                for name, data in sorted(members.items()):
                    info = tarfile.TarInfo(name); info.size = len(data); info.mode = 0o644
                    tar.addfile(info, io.BytesIO(data))
            buffer = io.BytesIO()
            with gzip.GzipFile(fileobj=buffer, mode='wb', mtime=0) as packed:
                packed.write(raw.getvalue())
            self.packages[arch] = buffer.getvalue()
            producer = oci.producers[arch]
            producer.update({k: oci.assembly[k] for k in ('revision', 'tree', 'run_id', 'run_attempt')})
            producer['materials']['corresponding_source'] = 'sha256:' + sha(self.packages[arch])
            producer['materials']['native_root'] = 'sha256:' + sha(('synthetic build root ' + arch).encode())
        receipt = oci.assemble()
        self.image, self.index = oci.output, receipt['index']
        self.archive = receipt['archive'][7:]
        self.producers = oci.producers
        platforms = {}
        with contextlib.redirect_stdout(io.StringIO()):
            load(oci_file).inspect(self.image, self.index, REV, self.checkout, origin=ORIGIN, evidence=platforms)
        qualify = __import__('runpy').run_path(str(self.tools/'native-qualify.py'))
        runtime = self.producer/'runtime'
        self.evidence = {}
        for arch in ARCHES:
            producer = self.producers[arch]
            decoder = producer['files']['podcairn-ffmpeg']
            source = producer['materials']['corresponding_source']
            report = debian.assess(closures[arch], tracker, retrieval, arch, 'native', linked[arch])
            dispositions = native.final_advisories(native.read_json(runtime/'native-advisories.json'), arch,
                {'config_components.h': config, 'ffmpeg-link.map': link_map}, common,
                {'decoder_sha256': decoder[7:], 'source_sha256': source[7:]}, runtime)
            self.evidence[arch] = {
                'revision': REV, 'tree': oci.assembly['tree'], 'run_id': RUN, 'run_attempt': ATTEMPT,
                'format': 'fixed-native-v1',
                'architecture': arch, 'runtime': 'sha256:'+'6'*64, 'workspace': 'sha256:'+'7'*64,
                'runtime_source': common, 'decoder_sha256': decoder, 'source_sha256': source,
                'native_root': producer['materials']['native_root'], 'runtime_image': platforms[arch]['config'],
                'debian_linked': {'state': 'reviewed', 'unresolved': 0, 'tracker': {
                    **retrieval, 'retrieved': retrieval['retrieved'].replace('Z', '+00:00')}},
                'debian_advisory_scope': 'sha256:' + debian.canonical_digest(report['components']),
                'ffmpeg': dispositions,
                'sbom': qualify['native_sbom'](arch, decoder, source, linked[arch], json.loads(closures[arch]))}

    def add_zip(self, kind, members):
        row = dict(id=len(self.records)+1, name=f'{kind}-{REV}-{ATTEMPT}', expired=False,
                   workflow_run=dict(id=123, repository_id=1476064868, head_repository_id=1476064868, head_branch='main', head_sha=REV))
        self.records.append(row)
        self.write_zip(row, members)
        return row

    def write_zip(self, row, members):
        path = self.remote / f"{row['id']}.zip"
        with zipfile.ZipFile(path, 'w') as archive:
            for name, value in members.items():
                archive.writestr(name, value)
        row.update(size_in_bytes=path.stat().st_size, digest='sha256:'+sha(path.read_bytes()))

    def prepare(self, target, mode='prepare'):
        prefix = f'repos/{REPO}/'
        ref = {'object': {'type': 'commit', 'sha': REV}}
        path = prefix+f'actions/runs/{RUN}'
        api = {prefix+'git/ref/heads/main':ref, prefix+f'git/ref/tags/{TAG}':ref, path:self.run_record,
               path+f'/attempts/{ATTEMPT}':self.run_record,
               path+f'/attempts/{ATTEMPT}/jobs?per_page=100':[dict(total_count=len(self.jobs), jobs=self.jobs)],
               path+'/artifacts?per_page=100':[dict(total_count=len(self.records), artifacts=self.records)]}
        (self.remote/'api.json').write_text(json.dumps(api))
        return subprocess.run([sys.executable,'-B','tools/prepare-release.py',mode,TAG,REV,RUN,ATTEMPT,self.index,self.archive,str(target)],
                              cwd=self.checkout, env=self.env, capture_output=True, text=True, timeout=30)

    def write_native_fixture(self, observations):
        (self.remote/'native-vendor.json').write_text(json.dumps(observations['alpine']))
        for origin, records in observations['nvd'].items():
            (self.remote/('native-nvd-'+origin+'.json')).write_text(json.dumps({
                'vulnerabilities': [{'cve': record} for record in records.values()],
                'totalResults': len(records), 'startIndex': 0}))
        for ident, record in observations['cna'].items():
            (self.remote/(ident+'.json')).write_text(json.dumps(record))

    def test_prepare_and_refusals(self):
        target = self.root/'prepared'
        result = self.prepare(target)
        self.assertEqual(result.returncode, 0, result.stdout+result.stderr)
        self.assertTrue((target/'sources/native-source-binding.json').is_file())
        result = self.prepare(target, 'recheck')
        self.assertEqual(result.returncode, 0, result.stdout+result.stderr)
        changed = dict(self.go_db_data)
        ident = 'ID/GO-2020-9999.json'
        changed[ident] = dict(changed[ident], details='changed synthetic advisory')
        self.write_go_fixture(changed)
        self.assertNotEqual(self.prepare(target, 'recheck').returncode, 0)
        self.write_go_fixture(self.go_db_data)
        import copy
        native_changed = copy.deepcopy(self.native_observations)
        next(iter(native_changed['nvd']['ffmpeg'].values()))['descriptions'][0]['value'] = 'changed native advisory'
        self.write_native_fixture(native_changed)
        self.assertNotEqual(self.prepare(target, 'recheck').returncode, 0)
        self.write_native_fixture(self.native_observations)
        # Publication must read the staged source bytes anonymously and refuse
        # a missing, private or substituted public asset before registry writes.
        release = load(self.tools/'release-sources.py')
        assets = {name: ((target/'sources/runtime' if name in release.native.SOURCE_FILES else target/'sources')/name).read_bytes()
                  for name in (*release.LIMITS, release.BINDING)}
        metadata = dict(tag_name=TAG, draft=False, prerelease=False, published_at=stamp(dt.datetime.now(dt.timezone.utc)),
            assets=[dict(name=name, state='uploaded', size=len(data),
                browser_download_url=f'https://github.com/{REPO}/releases/download/{TAG}/{name}') for name,data in assets.items()])
        def open_url(url):
            if url == f'https://api.github.com/repos/{REPO}/releases/tags/{TAG}':
                return io.BytesIO(json.dumps(metadata).encode())
            return io.BytesIO(assets[url.rsplit('/',1)[-1]])
        release.public_sources(TAG, target, open_url)
        metadata['draft'] = True
        with self.assertRaises(ValueError): release.public_sources(TAG, target, open_url)
        metadata['draft'] = False
        assets[release.BINDING] = b'X'*len(assets[release.BINDING])
        with self.assertRaises(ValueError): release.public_sources(TAG, target, open_url)
        # A modified staged SBOM must not be used by a rechecked release.
        staged = target/'sboms/amd64-native-evidence.json'
        saved = staged.read_bytes(); staged.write_bytes(b'{}')
        self.assertNotEqual(self.prepare(target, 'recheck').returncode, 0)
        staged.write_bytes(saved)
        original = self.source_members
        cases = [({k:v for k,v in original.items() if k!='runtime/native-runtime-source.tar'}, 'missing'),
                 (dict(original, extra=b'synthetic'), 'extra'),
                 (dict(original, **{'ffmpeg-inputs/native-notices/gcc-COPYING': b'tampered'}), 'notice'),
                 (dict(original, **{'runtime/native-advisories.json': original['runtime/native-advisories.json'].replace(b'"pending"', b'"final"')}), 'advisory'),
                 (dict(original, **{'runtime/native-source-record.json': original['runtime/native-source-record.json'].replace(b'"attempt":"1"', b'"attempt":"2"')}), 'attempt')]
        for members, label in cases:
            with self.subTest(label=label):
                self.write_zip(self.source_artifact, members)
                bad = self.root/('bad-'+label)
                result = self.prepare(bad)
                self.assertNotEqual(result.returncode, 0, result.stdout)
                self.assertFalse((bad/'sources/native-source-binding.json').exists())
        self.write_zip(self.source_artifact, original)
        # A different architecture's corresponding source cannot stand in.
        self.write_zip(self.package_artifacts['arm64'], {'ffmpeg-source.tar.gz': self.packages['amd64']})
        self.assertNotEqual(self.prepare(self.root/'swapped-source').returncode, 0)
        self.write_zip(self.package_artifacts['arm64'], {'ffmpeg-source.tar.gz': self.packages['arm64']})
        self.assertEqual(self.prepare(target, 'recheck').returncode, 0)
        # A changed Debian vendor record for a linked source demands requalification.
        tracker = json.loads((self.remote/'debian-tracker.json').read_text())
        tracker['glibc']['CVE-2099-0002'] = {'releases': {'trixie': {'status': 'open', 'repositories': {'trixie': GLIBC}}}}
        (self.remote/'debian-tracker.json').write_text(json.dumps(tracker))
        self.assertNotEqual(self.prepare(target, 'recheck').returncode, 0)
        del tracker['glibc']['CVE-2099-0002']
        (self.remote/'debian-tracker.json').write_text(json.dumps(tracker))
        self.source_artifact['name'] = self.source_artifact['name'][:-1]+'2'
        self.assertNotEqual(self.prepare(self.root/'wrong-attempt').returncode, 0)


if __name__ == '__main__':
    unittest.main()
