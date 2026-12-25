"""Synthetic race transport and execution-accounting regressions."""
import importlib.util
import json
import os
import subprocess
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("race", Path(__file__).with_name("race-shard.py"))
race = importlib.util.module_from_spec(spec)
spec.loader.exec_module(race)


class Bundle(unittest.TestCase):
    def test_artifact_origin_and_contents(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "root"
            root.mkdir()
            (root / "pkg").mkdir()
            bundle = Path(tmp) / "bundle"
            bundle.mkdir()
            binary = bundle / "package-0.test"
            binary.write_bytes(b"synthetic executable")
            identity = {"revision": "1" * 40, "tree": "2" * 40, "go": {"GOVERSION": "go1.27.5"}, "run": "1", "attempt": "1"}
            value = {"identity": identity, "packages": [{"package": "example.invalid/pkg", "directory": "pkg", "file": binary.name,
                        "sha256": race.sha(binary), "names": ["TestExample", "FuzzSeed"]}]}
            manifest = bundle / "manifest.json"
            with patch.object(race, "source_identity", return_value=(root, identity)), \
                    patch.object(race, "verify_build"), patch.object(race, "listed_tests", return_value=["TestExample", "FuzzSeed"]):
                manifest.write_text(json.dumps(value))
                expected = race.sha(manifest)
                self.assertEqual(list(race.read_bundle(bundle, expected)), ["example.invalid/pkg"])
                self.assertEqual(binary.stat().st_mode & 0o777, 0o700)
                with patch.object(race, "source_identity", return_value=(root, dict(identity, attempt="2"))):
                    with self.assertRaises(ValueError):
                        race.read_bundle(bundle, expected, "1")
                    with self.assertRaises(ValueError):
                        race.read_bundle(bundle, expected, "3")
                    with self.assertRaises(ValueError):
                        race.read_bundle(bundle, expected)

                with self.assertRaisesRegex(ValueError, "manifest checksum"):
                    race.read_bundle(bundle, "0" * 64)
                for key in ("revision", "tree", "run", "attempt", "go"):
                    manifest.write_text(json.dumps(dict(value, identity=dict(identity, **{key: "wrong"}))))
                    with self.assertRaisesRegex(ValueError, "another revision"):
                        race.read_bundle(bundle, race.sha(manifest))
                for field, val in (("directory", ".."), ("file", "../package-0.test"), ("names", ["TestMissing"]), ("sha256", "0" * 64)):
                    manifest.write_text(json.dumps(dict(value, packages=[dict(value["packages"][0], **{field: val})])))
                    with self.assertRaises(ValueError):
                        race.read_bundle(bundle, race.sha(manifest))
                manifest.write_text(json.dumps(value))
                (bundle / "extra").touch()
                with self.assertRaisesRegex(ValueError, "bundle file"):
                    race.read_bundle(bundle, expected)
                (bundle / "extra").unlink()
                binary.write_bytes(b"changed")
                with self.assertRaisesRegex(ValueError, "binary checksum"):
                    race.read_bundle(bundle, expected)

    def test_isolated_scale_workloads_and_complete_partition(self):
        app = race.DECODER_PACKAGE
        names = [(app, name) for name, _ in race.ISOLATED]
        names += [(app, f"TestOrdinary{i}") for i in range(100)]
        names += [(app, name) for name in sorted(race.DECODER_TESTS - {n for n, _ in race.ISOLATED})]
        shards = race.partition(names, race.SHARD_COUNT)
        self.assertEqual(len(shards), 37)
        for i, (name, timeout) in enumerate(race.ISOLATED):
            self.assertEqual(shards[i], [(app, name)])
            self.assertEqual(timeout, ("15m", "12m", "15m", "8m", "8m", "12m", "12m")[i])
        self.assertEqual(sorted(t for shard in shards for t in shard), sorted(names))
        self.assertTrue(all(shards))
        with self.assertRaises(ValueError):
            race.partition(names[1:], race.SHARD_COUNT)
        with self.assertRaises(ValueError):
            race.partition(names + [("other", race.ISOLATED[0][0])], race.SHARD_COUNT)

    def test_decoder_phase_split(self):
        app = race.DECODER_PACKAGE
        self.assertEqual(sorted(race.phase_shards("independent") + race.phase_shards("decoder")),
                         list(range(race.SHARD_COUNT)))
        self.assertEqual(race.PHASES.count("independent") - sum(
            name not in race.DECODER_TESTS for name, _ in race.ISOLATED), race.INDEPENDENT_GENERAL)
        names = [(app, name) for name, _ in race.ISOLATED]
        names += [(app, f"TestOrdinary{i}") for i in range(60)]
        names += [("other/package", name) for name in sorted(race.DECODER_TESTS)[:5]]
        names += [(app, name) for name in sorted(race.DECODER_TESTS - {n for n, _ in race.ISOLATED})]
        for i, shard in enumerate(race.partition(names, race.SHARD_COUNT)):
            # Only the listed application tests wait for the decoder.
            self.assertTrue(all(race.needs_decoder(t) == (race.PHASES[i] == "decoder") for t in shard))
        race.check_decoder_inventory(names)
        with self.assertRaisesRegex(ValueError, "missing tests"):
            race.check_decoder_inventory([t for t in names if t != (app, sorted(race.DECODER_TESTS)[0])])
        inventory = {app: {n for _, n in names if _ == app}, "other/package": set(sorted(race.DECODER_TESTS)[:5])}
        independent = race.phase_inventory(inventory, "independent")
        self.assertFalse(independent[app] & race.DECODER_TESTS)
        self.assertEqual(independent["other/package"], inventory["other/package"])
        parts = [race.phase_inventory(inventory, "decoder", i)[app] for i in range(race.DECODER_PARTS)]
        self.assertTrue(all(parts))
        self.assertEqual(sorted(name for part in parts for name in part), sorted(race.DECODER_TESTS))
        self.assertEqual(parts[1], race.decoder_part(1))
        for phase, part in (("decoder", None), ("decoder", race.DECODER_PARTS), ("decoder", -1),
                            ("independent", 0), (None, 0)):
            with self.assertRaises(ValueError):
                race.phase_inventory(inventory, phase, part)
        self.assertEqual(race.phase_inventory(inventory, None), inventory)
        with patch.dict(os.environ, {}, clear=True):
            race.decoder_phase_environment("independent")
            with self.assertRaisesRegex(ValueError, "requires the qualified"):
                race.decoder_phase_environment("decoder")
        with patch.dict(os.environ, {"PODCAIRN_TEST_DECODER": "relative/decoder"}, clear=True):
            with self.assertRaisesRegex(ValueError, "requires the qualified"):
                race.decoder_phase_environment("decoder")
        with patch.dict(os.environ, {"PODCAIRN_TEST_DECODER": "/opt/decoder"}, clear=True):
            race.decoder_phase_environment("decoder")
            with self.assertRaisesRegex(ValueError, "without a test decoder"):
                race.decoder_phase_environment("independent")
        listed = (Path(race.__file__).with_name("decoder-tests.txt")).read_text().splitlines()
        body = [line for line in listed if line and not line.startswith("#")]
        self.assertEqual(body, sorted(body))

    def test_batch_plan_and_timing_data(self):
        names = [("app", "TestArchiveExplorerLargeCatalogue"), ("other", "TestUnknown")]
        names += [("app", f"TestNew{i}") for i in range(18)]
        plan = race.batch_plan(names)
        self.assertEqual(plan, race.batch_plan(list(reversed(names))))
        self.assertEqual(sorted((p, n) for p, batch in plan for n in batch), sorted(names))
        self.assertIn(("app", ["TestArchiveExplorerLargeCatalogue"]), plan)
        self.assertEqual(race.cost(("app", "TestUnknown")), 30)
        for package, batch in plan:
            self.assertTrue(len(batch) == 1 or sum(race.cost((package, n)) for n in batch) <= race.BATCH_TARGET)
        for changed in (names[1:], names + [("new", "TestAdded")], names[:-1] + [("app", "TestRenamed")]):
            self.assertEqual(sorted((p, n) for p, batch in race.batch_plan(changed) for n in batch), sorted(changed))
        for invalid in ([], names + names[:1]):
            with self.assertRaises(ValueError):
                race.batch_plan(invalid)
        with tempfile.TemporaryDirectory() as tmp:
            data = Path(tmp) / "timings.tsv"
            for invalid in ("", "TestA\t0\n", "TestA\t2\nTestA\t3\n", "bad\t3\n"):
                data.write_text(invalid)
                with self.assertRaises(ValueError):
                    race.load_costs(data)

    def test_batch_execution_accounting(self):
        def event(action, name=None, package="app"):
            result = dict(Package=package, Action=action)
            if name is not None:
                result["Test"] = name
            return result
        valid = [event("start"), event("run", "TestOne"), event("run", "TestOne/sub"),
                 event("pass", "TestOne/sub"), event("pass", "TestOne"), event("pass")]
        race.check_race_events(valid, "app", ["TestOne"])
        for invalid in ([], valid[1:], valid[:-1], valid[:1] + valid[4:], valid + [event("pass")],
                        valid[:2] + [event("run", "TestForeign/sub"), event("pass", "TestForeign/sub")] + valid[2:],
                        valid[:2] + [event("output", package="other")] + valid[2:],
                        valid[:2] + [event("bad", "TestOne")] + valid[2:],
                        valid[:2] + [event("run", "TestOne")] + valid[2:],
                        valid[:4] + [event("fail", "TestOne"), event("pass")],
                        valid[:1] + [event("pass", "TestOne"), event("run", "TestOne"), event("pass")],
                        valid[:2] + [None] + valid[2:]):
            with self.assertRaises(ValueError):
                race.check_race_events(invalid, "app", ["TestOne"])
        for names in ([], ["TestOne", "TestOne"], ["TestOne", "TestMissing"]):
            with self.assertRaises(ValueError):
                race.check_race_events(valid, "app", names)

    def test_child_process_admission(self):
        valid = [dict(Package="app", Action=action, **({"Test": name} if name else {}))
                 for action, name in (("start", None), ("run", "TestOne"), ("pass", "TestOne"), ("pass", None))]
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            fake = root / "go"
            fake.write_text('#!/bin/sh\ncat "$EVENTS"\nexit "$CHILD_STATUS"\n')
            fake.chmod(0o700)
            events = root / "events"
            with patch.dict(os.environ, PATH=f"{root}:{os.environ['PATH']}", EVENTS=str(events), CHILD_STATUS="0"):
                events.write_text("\n".join(map(json.dumps, valid)) + "\n")
                race.run_package("app", root / "test", root, ["TestOne"], "1s")
                with patch.dict(os.environ, CHILD_STATUS="1"), self.assertRaises(subprocess.CalledProcessError):
                    race.run_package("app", root / "test", root, ["TestOne"], "1s")
                for invalid in ("", "not JSON\n", "null\n", "\n".join(map(json.dumps, valid[:-1])) + "\n"):
                    events.write_text(invalid)
                    with self.assertRaises(ValueError):
                        race.run_package("app", root / "test", root, ["TestOne"], "1s")

    def test_build_metadata(self):
        go = {"GOVERSION": "go1.27.5", "GOOS": "linux", "GOARCH": "amd64"}
        good = "file: go1.27.5\n\tpath\texample.invalid/pkg.test\n\tbuild\t-race=true\n\tbuild\tCGO_ENABLED=1\n\tbuild\tGOOS=linux\n\tbuild\tGOARCH=amd64"
        with patch.object(race, "command", return_value=good):
            race.verify_build(Path("file"), "example.invalid/pkg", go)
        for old, new in (("-race=true", "-race=false"), ("amd64", "arm64"), ("go1.27.5", "go1.27.4"), ("pkg.test", "other.test")):
            with patch.object(race, "command", return_value=good.replace(old, new)), self.assertRaises(ValueError):
                race.verify_build(Path("file"), "example.invalid/pkg", go)

    def test_ordinary_inventory_and_execution(self):
        packages = [{"ImportPath": "main"}, {"ImportPath": "app", "TestGoFiles": ["app_test.go"]},
                    {"ImportPath": "probe", "XTestGoFiles": ["probe_test.go"]}]
        def event(p, a, name=None, output=None):
            result = dict(Package=p, Action=a)
            if name is not None:
                result["Test"] = name
            if output is not None:
                result["Output"] = output
            return result
        listing = [event("main", "start"), event("main", "skip"), event("app", "start"),
                   event("app", "output", output="TestApp\n"), event("app", "output", output="FuzzSeed\n"),
                   event("app", "pass"), event("probe", "start"),
                   event("probe", "output", output="TestProbe\n"), event("probe", "pass")]
        inventory = race.ordinary_inventory(packages, listing)
        self.assertEqual(inventory, {"main": set(), "app": {"TestApp", "FuzzSeed"}, "probe": {"TestProbe"}})
        events = [event("main", "start"), event("main", "skip"), event("app", "start"),
                  event("app", "run", "TestApp"), event("app", "pass", "TestApp"),
                  event("app", "run", "FuzzSeed"), event("app", "pass", "FuzzSeed"), event("app", "pass"),
                  event("probe", "start"), event("probe", "run", "TestProbe"),
                  event("probe", "pass", "TestProbe"), event("probe", "pass")]
        race.check_ordinary_events(events, inventory)
        race.check_ordinary_events(events[:1] + [event("main", "pass")] + events[2:], inventory)
        for bad in (events[:-1], events[:-4], events[:5] + events[7:], events + [event("other", "start")],
                    events + [event("app", "pass")], events[:7] + [event("app", "skip")] + events[8:]):
            with self.assertRaises(ValueError):
                race.check_ordinary_events(bad, inventory)
        with self.assertRaises(ValueError):
            race.ordinary_inventory(packages, listing[:-2] + [event("probe", "pass")])

    def test_required_stress_and_skip_reason(self):
        def events(name, status="pass", message=""):
            return [dict(Package="synthetic", Test=name, Action=a, Output=message) for a in ("run", "output", status)]
        for mode, names in (("deep", race.DEEP), ("filesystem", race.FILESYSTEM)):
            complete = [e for name in names for e in events(name)]
            race.check_events(complete, **{mode: True})
            with self.assertRaises(ValueError):
                race.check_events(complete[:-3], **{mode: True})
            with self.assertRaises(ValueError):
                race.check_events(complete[:-1] + [dict(complete[-1], Action="skip")], **{mode: True})
        for name, reason in race.SEPARATE.items():
            race.check_events(events(name, "skip", reason + "\n"))
            with self.assertRaises(ValueError):
                race.check_events(events(name, "skip", "unexpected reason"))
        self.assertIn("TestArchiveInventoryBeyondHistoricalLimits", race.DEEP & race.FILESYSTEM)
        self.assertNotIn("TestArchiveInventoryBeyondHistoricalLimits", race.SEPARATE)


if __name__ == "__main__":
    unittest.main()
