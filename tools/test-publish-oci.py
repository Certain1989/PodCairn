"""Exercise the real publisher with synthetic commands and a PTY, never a registry."""
import hashlib
import datetime as dt
import json
import os
from pathlib import Path
import errno
import pty
import select
import signal
import subprocess
import sys
import tempfile
import time
import unittest

SCRIPT = Path(__file__).with_name("publish-oci.sh").resolve()
REV = "1" * 40
INDEX_BYTES = b"synthetic index"
INDEX = "sha256:" + hashlib.sha256(INDEX_BYTES).hexdigest()
MOCK = r'''
import os, sys
from pathlib import Path
root = Path(os.environ["MOCK_ROOT"])
scenario = os.environ["MOCK_SCENARIO"]
args = sys.argv[1:]
tool = Path(sys.argv[0]).name
rev = "1" * 40
def counter(name):
    p = root / name
    n = int(p.read_text()) + 1 if p.exists() else 1
    p.write_text(str(n))
    return n
if tool == "python3":
    if args[0:2] == ["-B", "tools/inspect-oci.py"]:
        assert Path(args[2]).read_bytes() == b"synthetic archive"
        assert args[-2:] == ["--origin", "https://github.com/Certain1989/PodCairn"]
        assert args[args.index("--decoder-component") + 1] == "admitted"
        if "--layout-directory" in args:
            d = Path(args[args.index("--layout-directory")+1])
            d.mkdir()
            (d / "synthetic").write_bytes(Path(args[2]).read_bytes())
        for arch in ("amd64", "arm64"):
            print(arch, "manifest", "sha256:" + "1" * 64, "config", "sha256:" + "2" * 64, "binary", "sha256:" + "3" * 64, "CA", "sha256:" + "4" * 64)
    elif args[0:2] == ["-B", "tools/prepare-release.py"]:
        assert args[3:7] == ["v1.0.0", rev, "123", "1"]
        if args[2] == "manual-prepare":
            if scenario == "preflight":
                print("unqualified validation run", file=sys.stderr); sys.exit(1)
            import shutil
            d = Path(args[-1]); d.mkdir(); shutil.copytree(root / "scans", d / "scans")
            (d / "podcairn.oci.tar").write_bytes(b"wrong archive" if scenario == "wrong-archive" else b"synthetic archive")
        elif args[2] == "manual-recheck":
            if scenario == "refs" and counter("refs") == 2:
                print("main changed", file=sys.stderr); sys.exit(1)
        else:
            raise AssertionError(args)
    elif args[0:2] == ["-B", "tools/release-scan-evidence.py"]:
        import subprocess
        sys.exit(subprocess.run([sys.executable, "-B", os.environ["MOCK_CHECKER"], *args[2:]]).returncode)
    elif args[0:2] == ["-B", "tools/release-sources.py"]:
        assert args[2] == "public"
        if scenario == "source-unavailable":
            print("public source unavailable", file=sys.stderr); sys.exit(1)
        (root / "source-verified").touch()
    elif args[0:2] in (["-B", "tools/compare-layout.py"], ["-B", "tools/release-sbom.py"]):
        pass
    else:
        raise AssertionError(args)
elif tool == "git":
    if args[0] == "rev-parse":
        if args[1] == "--show-toplevel":
            print(root / "checkout")
        elif args[1] == "--git-common-dir":
            print(root / "checkout" / ".git")
        else:
            print(rev)
    elif args[0] == "status":
        pass
    elif args[0] == "remote":
        print("https://github.com/Certain1989/PodCairn")
    elif args[0] == "ls-remote":
        n = counter("refs")
        print(rev + "\trefs/heads/main")
        print(("2" * 40 if scenario == "refs" and n == 2 else rev) + "\trefs/tags/v1.0.0")
    elif args[0] != "merge-base":
        raise AssertionError(args)
elif tool == "skopeo":
    if args == ["--version"]:
        print("skopeo version 1.12.0" if scenario == "transport" else "skopeo version 1.18.0")
    elif args[0] == "inspect":
        target = args[-1]
        if target.startswith("docker://"):
            assert target == "docker://ghcr.io/certain1989/podcairn:1.0.0"
            if (root / "published").exists():
                assert "--no-creds" in args
                if scenario == "private": sys.exit(1)
                sys.stdout.buffer.write(b"synthetic index")
            else:
                n = counter("absence")
                if scenario == "existing" and n == 2:
                    sys.stdout.buffer.write(b"existing")
                else:
                    if scenario == "replace" and n == 2:
                        (root / "input.tar").write_bytes(b"replaced")
                    print("unauthorized" if scenario == "ambiguous" else "manifest unknown", file=sys.stderr)
                    sys.exit(1)
        else:
            assert target.startswith("oci:") and target.endswith((":candidate", ":verified"))
            if target.endswith(":candidate"):
                assert (Path(target.removeprefix("oci:").removesuffix(":candidate")) / "synthetic").read_bytes() == b"synthetic archive"
            sys.stdout.buffer.write(b"synthetic index")
    elif args[0] == "copy":
        src, dst = args[-2:]
        if dst.startswith("docker://"):
            assert dst == "docker://ghcr.io/certain1989/podcairn:1.0.0"
            assert src.startswith("oci:") and src.endswith("/layout:verified")
            assert (root / "source-verified").exists()
            assert Path(src.removeprefix("oci:").removesuffix(":verified")).is_dir()
            (root / "published").write_text(src)
        elif src.startswith("docker://"):
            assert "--src-no-creds" in args
            (root / "roundtrip").touch()
            Path(dst.removeprefix("oci:").removesuffix(":verified")).mkdir()
        else:
            assert src.startswith("oci:") and src.endswith("/source-layout:candidate")
            assert (Path(src.removeprefix("oci:").removesuffix(":candidate")) / "synthetic").read_bytes() == b"synthetic archive"
            Path(dst.removeprefix("oci:").removesuffix(":verified")).mkdir()
    else:
        raise AssertionError(args)
else:
    raise AssertionError(tool)
'''


def run_pty(cmd, cwd, env, answer, timeout=45):
    # Respond only after the real confirmation prompt; early failures must
    # terminate without needing input. Avoid external terminal recorders.
    master, slave = pty.openpty()
    process = None
    output = bytearray()
    try:
        process = subprocess.Popen(cmd, cwd=cwd, env=env, stdin=slave,
                                   stdout=slave, stderr=slave,
                                   start_new_session=True)
        os.close(slave)
        slave = None
        sent = False
        deadline = time.monotonic() + timeout
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise subprocess.TimeoutExpired(cmd, timeout, output=bytes(output))
            ready, _, _ = select.select([master], [], [], remaining)
            if not ready:
                raise subprocess.TimeoutExpired(cmd, timeout, output=bytes(output))
            try:
                data = os.read(master, 4096)
            except OSError as exc:
                if exc.errno != errno.EIO:  # Linux PTY slave has closed.
                    raise
                break
            if not data:
                break
            output.extend(data)
            if not sent and b"Type publish " in output:
                os.write(master, (answer + "\n").encode())
                sent = True
        code = process.wait(timeout=max(0.1, deadline - time.monotonic()))
        return subprocess.CompletedProcess(cmd, code, output.decode(errors="replace"), "")
    finally:
        if process is not None and process.poll() is None:
            os.killpg(process.pid, signal.SIGKILL)
            process.wait()
        if slave is not None:
            os.close(slave)
        os.close(master)


class Publisher(unittest.TestCase):
    def run_case(self, scenario, success):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            checkout = root / "checkout"
            (checkout / ".git").mkdir(parents=True)
            (checkout / "pkg/podcairn").mkdir(parents=True)
            (checkout / "pkg/podcairn/VERSION").write_text("1.0.1\n" if scenario == "version" else "1.0.0\n")
            bin_dir = root / "bin"
            bin_dir.mkdir()
            for tool in ("git", "skopeo", "python3"):
                exe = bin_dir / tool
                exe.write_text("#!" + sys.executable + "\n" + MOCK)
                exe.chmod(0o700)
            archive = root / "input.tar"
            archive.write_bytes(b"synthetic archive")
            auth = (checkout if scenario == "auth" else root) / "auth.json"
            auth.write_text("{}")
            auth.chmod(0o600)
            scans = root / "scans"
            scans.mkdir()
            stamp = (dt.datetime.now(dt.timezone.utc) - dt.timedelta(days=8 if scenario == "stale" else 1)).isoformat().replace("+00:00", "Z")
            for arch in ("amd64", "arm64"):
                receipt = {"architecture": arch, "revision": REV, "index": INDEX,
                           "archive_sha256": hashlib.sha256(archive.read_bytes()).hexdigest(),
                           "binary_sha256": "3" * 64, "run_id": "123", "run_attempt": "1",
                           "go_db_modified": "2020-01-01T00:00:00Z", "go_db_retrieved": stamp,
                           "go_db_source": "https://vuln.go.dev/vulndb.zip", "go_db_sha256": "a" * 64,
                           "go_scan_completed": stamp, "scan_completed": stamp,
                           "trivy": {"updated": stamp, "downloaded": stamp, "next_update": (dt.datetime.fromisoformat(stamp)+dt.timedelta(days=1)).isoformat().replace("+00:00", "Z"),
                                     "source": "mirror.gcr.io/aquasec/trivy-db:2", **{key: "a" * 64 for key in ("sha256", "metadata_sha256", "runtime_report_sha256", "builder_report_sha256")}},
                           "go_scanner": "v1.10.0", "image_scanner": "v0.77.0", "candidate_builder": "b"*64, "native_builder": "b"*64, "builder_config": "sha256:"+"c"*64}
                if arch == "arm64" and scenario == "receipt":
                    receipt["binary_sha256"] = "4" * 64
                if arch == "arm64" and scenario == "mixed":
                    receipt["run_attempt"] = "2"
                (scans / (arch + ".json")).write_text(json.dumps(receipt))
                (scans / (arch + "-sboms.json")).write_text("{}")
            env = dict(os.environ, PATH=str(bin_dir) + ":" + os.environ["PATH"],
                       MOCK_ROOT=tmp, MOCK_SCENARIO=scenario, PODCAIRN_RELEASE_AUTHFILE=str(auth),
                       PODCAIRN_RELEASE_RUN_ID="123", PODCAIRN_RELEASE_RUN_ATTEMPT="1",
                       MOCK_CHECKER=str(SCRIPT.with_name("release-scan-evidence.py")))
            cmd = ["bash", str(SCRIPT), "verify-published" if scenario == "read-only" else "publish", str(archive),
                   hashlib.sha256(archive.read_bytes()).hexdigest(), INDEX, REV, "v1.0.0"]
            answer = "cancel" if scenario == "cancel" else "publish v1.0.0 " + INDEX
            if scenario == "read-only":
                (root / "published").write_text("previous synthetic publication")
            result = run_pty(cmd, checkout, env, answer)
            self.assertEqual(result.returncode == 0, success, result.stdout + result.stderr)
            self.assertEqual((root / "published").exists(), success or scenario == "private")
            self.assertEqual((root / "roundtrip").exists(), success)
            if not success:
                reason = {"refs": "main changed", "existing": "Version tag exists",
                          "ambiguous": "Cannot establish tag absence", "auth": "auth file must be outside checkout",
                          "cancel": "publication not confirmed", "stale": "stale or future-dated release scan evidence",
                          "receipt": "scan evidence does not identify exact candidate bytes",
                          "mixed": "scan receipts are from different runs or attempts",
                          "version": "version tag does not match application version", "transport": "Skopeo below qualified feature floor", "private": "Anonymous registry inspection failed", "preflight": "unqualified validation run", "wrong-archive": "local archive differs from approved canonical artifact", "source-unavailable": "public source unavailable"}[scenario]
                self.assertIn(reason, result.stdout + result.stderr)
            if scenario == "read-only":
                self.assertEqual((root / "published").read_text(), "previous synthetic publication")
            if scenario == "replace":
                self.assertEqual(archive.read_bytes(), b"replaced")

    def test_read_only_recovery(self):
        self.run_case("read-only", True)

    def test_replaced_original_not_reopened(self):
        self.run_case("replace", True)

    def test_missing_public_source(self):
        self.run_case("source-unavailable", False)

    def test_wrong_transport(self):
        self.run_case("transport", False)

    def test_private_registry(self):
        self.run_case("private", False)

    def test_wrong_version(self):
        self.run_case("version", False)

    def test_changed_refs(self):
        self.run_case("refs", False)

    def test_existing_tag_after_confirmation(self):
        self.run_case("existing", False)

    def test_ambiguous_tag(self):
        self.run_case("ambiguous", False)

    def test_auth_in_checkout(self):
        self.run_case("auth", False)

    def test_stale_scan_receipts(self):
        self.run_case("stale", False)

    def test_wrong_binary_receipt(self):
        self.run_case("receipt", False)

    def test_mixed_attempt_receipts(self):
        self.run_case("mixed", False)

    def test_unqualified_canonical_run(self):
        self.run_case("preflight", False)

    def test_wrong_canonical_archive(self):
        self.run_case("wrong-archive", False)

    def test_cancel(self):
        self.run_case("cancel", False)


if __name__ == "__main__":
    unittest.main()
