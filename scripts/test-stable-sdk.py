"""Offline release checks. No GitHub writes or public module downloads."""
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
import zipfile

SCRIPT = Path(__file__).with_name("stable-sdk.py").resolve()
SDK = "github.com/kdlbs/kandev/pluginsdk"


class StableSDK(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.proxy = self.root / "proxy" / SDK / "@v"
        self.proxy.mkdir(parents=True)
        goroot = subprocess.check_output(["go", "env", "GOROOT"], text=True).strip()
        self.env = dict(os.environ, PATH=f"{self.root}:{goroot}/bin:{os.environ['PATH']}",
                        GOTOOLCHAIN="local", GOSUMDB="off",
                        GOPROXY=(self.root / "proxy").as_uri(), GONOPROXY="none")
        self.write("plugin.go", f'package plugin\nimport _ "{SDK}"\n')
        (self.proxy / "v0.10.0.mod").write_text(f"module {SDK}\ngo 1.26.0\n")
        (self.proxy / "v0.10.0.info").write_text('{"Version":"v0.10.0","Time":"2026-01-01T00:00:00Z"}')
        self.record = dict(schema_version=1, sdk_version="0.10.0", host_release="0.111.2",
                           min_kandev_version="0.111.2", api_versions=[1, 2])
        self.write("manifest.yaml", 'min_kandev_version: "0.111.2"\n')
        self.write(".kandev-pack-ref", "a" * 40 + "\n")
        self.write("go.mod", f"module example.test/plugin\ngo 1.26.0\nrequire {SDK} v0.10.0\n")
        self.write("gh", """#!/bin/sh
set -eu
case "$2" in
  */releases/tags/*)
    test -z "${MISSING:-}" || exit 1
    tag=$(echo "${2#*/tags/}" | sed 's/%2F/\\//')
    printf '{"tag_name":"%s","draft":false,"prerelease":%s}' "$tag" "${PRE:-false}" ;;
  */commits/v*) printf '{"sha":"%s"}' "${HOST_SHA:-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa}" ;;
  */commits/pluginsdk*) echo '{"sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}' ;;
  *) exit 2 ;;
esac
""")
        (self.root / "gh").chmod(0o755)

    def write(self, name, data):
        (self.root / name).write_text(data)

    def run_sdk(self, ok=False, **env):
        with zipfile.ZipFile(self.proxy / "v0.10.0.zip", "w") as archive:
            root = SDK + "@v0.10.0/"
            archive.writestr(root + "sdk-release.json", json.dumps(self.record))
            archive.writestr(root + "sdk.go", "package pluginsdk\n")
            archive.write(self.proxy / "v0.10.0.mod", root + "go.mod")
        self.env["GOMODCACHE"] = tempfile.mkdtemp(dir=self.root)
        result = subprocess.run(["python3", str(SCRIPT), "verify"], cwd=self.root,
                                env={**self.env, **env}, capture_output=True, text=True)
        self.assertEqual(result.returncode == 0, ok, result.stderr)

    def test_check_published_dependency(self):
        self.run_sdk(ok=True)
        self.write(".kandev-pack-ref", "b" * 40)
        self.run_sdk()
        self.assertEqual((self.root / ".kandev-pack-ref").read_text(), "b" * 40)

    def test_no_automatic_upgrade(self):
        self.write("go.mod", (self.root / "go.mod").read_text().replace("v0.10.0", "v0.9.0"))
        result = subprocess.run(["python3", str(SCRIPT), "prepare"], cwd=self.root,
                                env=self.env, capture_output=True, text=True)
        self.assertNotEqual(result.returncode, 0)
        self.run_sdk()
        self.assertIn("v0.9.0", (self.root / "go.mod").read_text())

    def test_publication_required(self):
        for env in [dict(MISSING="1"), dict(PRE="true"), dict(HOST_SHA="b"*40)]:
            self.run_sdk(**env)
        self.assertIn("0.111.2", (self.root / "manifest.yaml").read_text())

    def test_reject_incompatible_metadata(self):
        for key, value in [("sdk_version", "0.9.0"), ("api_versions", [2]),
                           ("min_kandev_version", None), ("host_release", None),
                           ("min_kandev_version", "0.109.0"), ("min_kandev_version", "0.112.0")]:
            with self.subTest(key=key, value=value):
                original = self.record[key]
                self.record[key] = value
                self.run_sdk()
                self.record[key] = original

    def test_never_downgrade_or_repair_a_released_pin(self):
        self.run_sdk(ok=True)
        self.write("manifest.yaml", 'min_kandev_version: "0.109.0"\n')
        self.run_sdk()
        self.assertIn("0.109.0", (self.root / "manifest.yaml").read_text())
        self.write("go.mod", (self.root / "go.mod").read_text().replace("v0.10.0", "v0.11.0"))
        self.run_sdk()
        self.assertIn("v0.11.0", (self.root / "go.mod").read_text())

    def test_no_local_replacement(self):
        self.write("go.mod", (self.root / "go.mod").read_text() + f"replace {SDK} => ../local\n")
        self.run_sdk()


if __name__ == "__main__":
    unittest.main()
