"""Synthetic positive inventory and scan-result controls."""
import copy
import importlib.util
from pathlib import Path
import unittest

spec = importlib.util.spec_from_file_location("check", Path(__file__).with_name("check-trivy-report.py"))
check = importlib.util.module_from_spec(spec)
spec.loader.exec_module(check)
IMAGE = "sha256:" + "a" * 64
BUILD = {"Path": check.MAIN_MODULE, "Main": {"Path": check.MAIN_MODULE, "Version": "(devel)"},
         "GoVersion": "go1.27.5", "Deps": [{"Path": "modernc.org/sqlite", "Version": "v1.2.3"},
             {"Path": "golang.org/x/crypto", "Version": "v1.2.4"}, {"Path": "github.com/coreos/go-oidc/v3", "Version": "v3.2.1"}]}
EXPECTED = check.linked_inventory(BUILD)


def sbom():
    return {"bomFormat": "CycloneDX", "components": [{"name": p, "version": v or None,
            "purl": "pkg:golang/" + p} for p, v in EXPECTED.items()]}


def validate(value, evidence=None):
    check.validate(value, "synthetic:image", IMAGE, EXPECTED, sbom() if evidence is None else evidence)


def report():
    return {"SchemaVersion": 2, "ArtifactType": "container_image", "ArtifactName": "synthetic:image",
            "Metadata": {"ImageID": IMAGE}, "Results": [{"Target": "podcairn", "Class": "lang-pkgs", "Type": "gobinary",
                "Packages": [{"Name": p, "Version": v} for p, v in EXPECTED.items() if p != check.MAIN_MODULE]}]}


class Trivy(unittest.TestCase):
    def test_clean(self):
        value = report()
        validate(value)
        value["Results"][0]["Vulnerabilities"] = []
        validate(value)

    def test_local_main_module_unversioned(self):
        for main in ({"Name": check.MAIN_MODULE, "Version": ""}, {"Name": check.MAIN_MODULE}):
            value = report()
            value["Results"][0]["Packages"].append(main)
            validate(value)
        value = report()
        value["Results"][0]["Packages"].append({"Name": "modernc.org/sqlite"})
        with self.assertRaises(ValueError):
            validate(value)

    def test_complete_linked_evidence(self):
        for mutate in (lambda p: p.pop(), lambda p: p.append(dict(p[0])),
                       lambda p: p[0].update(Version="v0.0.0"),
                       lambda p: p.append({"Name": "unexpected", "Version": "v1"})):
            value = report()
            mutate(value["Results"][0]["Packages"])
            with self.assertRaises(ValueError):
                validate(value)
        for mutate in (lambda p: p.pop(), lambda p: p.append(dict(p[0])),
                       lambda p: p[1].update(version="v0.0.0")):
            evidence = sbom()
            mutate(evidence["components"])
            with self.assertRaises(ValueError):
                validate(report(), evidence=evidence)
        with self.assertRaises(ValueError):
            check.validate(report(), "synthetic:image", IMAGE, EXPECTED, None)
        for mutate in (lambda b: b.update(Deps=[]), lambda b: b.update(GoVersion="devel"),
                       lambda b: b["Deps"][0].update(Replace={"Path": "./local"}),
                       lambda b: b["Deps"].append(dict(b["Deps"][0]))):
            info = copy.deepcopy(BUILD)
            mutate(info)
            with self.assertRaises(ValueError):
                check.linked_inventory(info)

    def test_not_clean(self):
        base = report()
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
                validate(value)


if __name__ == "__main__":
    unittest.main()
