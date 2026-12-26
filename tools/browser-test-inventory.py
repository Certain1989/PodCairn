#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Discover and classify every browser-tagged integration test family."""
import re
import subprocess
import sys

FAMILIES = {
    "TestRealBrowserForms": 200,
    "TestRealBrowserRSSManagement": 120,
    "TestRealBrowserOIDC": 90,
    "TestRealBrowserBackup": 65,
    "TestRealBrowserDirectory": 55,
    "TestRealBrowserThemeAndScope": 90,
    "TestRealBrowserTrustedNetwork": 65,
    "TestRealBrowserReconciliation": 120,
    "TestRealBrowserNotifications": 75,
    "TestRealBrowserSettings": 90,
    "TestRealBrowserEveryButton": 200,
    "TestRealBrowserUnsentInput": 180,
}


def inventory(output):
    names = [line.strip() for line in output.splitlines()
             if line.strip().startswith("TestRealBrowser")]
    if not names or len(names) != len(set(names)):
        raise ValueError("browser test inventory is empty or duplicated")
    if any(re.fullmatch(r"TestRealBrowser[A-Za-z0-9_]*", name) is None for name in names):
        raise ValueError("invalid browser test inventory row")
    unknown = set(names) - FAMILIES.keys()
    missing = FAMILIES.keys() - set(names)
    if unknown:
        raise ValueError("unclassified browser test family")
    if missing:
        raise ValueError("required browser test family is missing")
    return [(name, FAMILIES[name]) for name in sorted(names)]


def discover():
    result = subprocess.run(["go", "test", "-tags=browser", "-list", "^TestRealBrowser",
                             "./pkg/podcairn"], check=True, capture_output=True,
                            text=True, timeout=120)
    return inventory(result.stdout)


if __name__ == "__main__":
    try:
        for name, seconds in discover():
            print(f"{name}\t{seconds}")
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        print("Browser test inventory failed closed (" + type(error).__name__ + "): " + str(error),
              file=sys.stderr)
        raise SystemExit(1) from None
