"""Synthetic positive inventory and scan-result controls."""
import copy
import importlib.util
from pathlib import Path
import unittest

spec = importlib.util.spec_from_file_location("check", Path(__file__).with_name("check-trivy-report.py"))
check = importlib.util.module_from_spec(spec)
spec.loader.exec_module(check)
IMAGE = "sha256:" + "a" * 64


def report(kind):
    runtime = kind == "runtime"
    return {"SchemaVersion": 2, "ArtifactType": "container_image", "ArtifactName": "synthetic:image",
            "Metadata": {"ImageID": IMAGE}, "Results": [{"Target": "podcairn" if runtime else "synthetic:image (alpine)",
                "Class": "lang-pkgs" if runtime else "os-pkgs", "Type": "gobinary" if runtime else "alpine",
                "Packages": [{"Name": p, "Version": v} for p, v in
                    ({"modernc.org/sqlite": "v1.2.3", "golang.org/x/crypto": "v1.2.3"} if runtime else
                     check.builder_pins.expected()).items()]}]}


class Trivy(unittest.TestCase):
    def test_clean(self):
        for kind in ("runtime", "builder"):
            value = report(kind)
            check.validate(value, "synthetic:image", IMAGE, kind)
            value["Results"][0]["Vulnerabilities"] = []
            check.validate(value, "synthetic:image", IMAGE, kind)

    def test_local_main_module_unversioned(self):
        for main in ({"Name": check.MAIN_MODULE, "Version": ""}, {"Name": check.MAIN_MODULE}):
            value = report("runtime")
            value["Results"][0]["Packages"].append(main)
            check.validate(value, "synthetic:image", IMAGE, "runtime")
        for kind, name in (("runtime", "modernc.org/sqlite"), ("builder", check.MAIN_MODULE)):
            value = report(kind)
            value["Results"][0]["Packages"].append({"Name": name})
            with self.assertRaises(ValueError):
                check.validate(value, "synthetic:image", IMAGE, kind)

    def test_builder_pin_mismatch(self):
        value = report("builder")
        value["Results"][0]["Packages"][0]["Version"] = "0.0.0-r0"
        with self.assertRaisesRegex(ValueError, "overlay version mismatch"):
            check.validate(value, "synthetic:image", IMAGE, "builder")

    def test_not_clean(self):
        base = report("runtime")
        values = [dict(base, Results=None), dict(base, Results=[]), dict(base, SchemaVersion=1),
                  dict(base, ArtifactName="wrong"), dict(base, Metadata={"ImageID": "sha256:" + "b"*64})]
        for change in ({"Packages": []}, {"Packages": [{"Name": "other", "Version": "1"}]},
                       {"Target": "wrong"}, {"Vulnerabilities": None},
                       {"Vulnerabilities": [{"VulnerabilityID": "CVE-2099-1234"}]}):
            value = copy.deepcopy(base)
            value["Results"][0].update(change)
            values.append(value)
        for value in values:
            with self.subTest(value=value), self.assertRaises(ValueError):
                check.validate(value, "synthetic:image", IMAGE, "runtime")


if __name__ == "__main__":
    unittest.main()
