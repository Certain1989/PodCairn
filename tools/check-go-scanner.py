"""Exercise the installed scanner with an isolated, wholly synthetic advisory.

This never uses or modifies the authoritative snapshot or emits a production
scan receipt. The toy program is inspected, not executed.
"""
import json
from pathlib import Path
import subprocess
import sys
import tempfile


ID = "GO-2000-999999"
OLD = "2020-01-01T00:00:00Z"


def main(scanner):
    scanner = Path(scanner).resolve(strict=True)
    with tempfile.TemporaryDirectory(prefix="podcairn-scanner-control-") as tmp:
        root = Path(tmp)
        db, src = root / "db", root / "source"
        (db / "index").mkdir(parents=True)
        (db / "ID").mkdir()
        src.mkdir()
        entries = {
            "index/db.json": {"modified": OLD},
            "index/modules.json": [{"path": "stdlib", "vulns": [{"id": ID, "modified": OLD}]}],
            "index/vulns.json": [{"id": ID, "modified": OLD, "aliases": []}],
            f"ID/{ID}.json": {"schema_version": "1.3.1", "id": ID, "modified": OLD,
                              "published": OLD, "summary": "Synthetic scanner control, not a vulnerability",
                              "database_specific": {"url": "https://example.invalid/synthetic-advisory"},
                              "affected": [{"package": {"name": "stdlib", "ecosystem": "Go"},
                                            "ranges": [{"type": "SEMVER", "events": [{"introduced": "0"}]}],
                                            "ecosystem_specific": {"imports": [{"path": "fmt", "symbols": ["Println"]}]}}]}}
        for path, data in entries.items():
            (db / path).write_text(json.dumps(data))
        (src / "go.mod").write_text("module example.invalid/scanner-control\n\ngo 1.27\n")
        main_file = src / "main.go"
        command = [str(scanner), "-db", db.as_uri(), "./..."]
        for source, expected in (("package main\nfunc main() {}\n", 0),
                                 ('package main\nimport "fmt"\nfunc main() { fmt.Println("synthetic") }\n', 3)):
            main_file.write_text(source)
            result = subprocess.run(command, cwd=src, text=True, stdout=subprocess.PIPE,
                                    stderr=subprocess.STDOUT, timeout=120)
            if result.returncode != expected or (expected == 3 and ID not in result.stdout):
                # Only this disposable synthetic source/database is involved.
                print(result.stdout)
                raise ValueError("synthetic Go scanner control did not produce expected result")
        print("Synthetic Go scanner controls: clean source accepted, reachable synthetic advisory refused")


if __name__ == "__main__":
    main(sys.argv[1])
