"""Resolve a published Kandev SDK in a disposable release checkout."""
import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import sys
from urllib.parse import quote

MODULE = "github.com/kdlbs/kandev/pluginsdk"
VERSION = "v0.10.0"


def command(*args):
    return subprocess.check_output(args, text=True)


def api(path):
    return json.loads(command("gh", "api", f"repos/kdlbs/kandev/{path}"))


def published_commit(tag):
    ref = quote(tag, safe="")
    release = api(f"releases/tags/{ref}")
    if release["tag_name"] != tag or release["draft"] or release["prerelease"]:
        raise ValueError(f"{tag} must be a public stable release")
    sha = api(f"commits/{ref}")["sha"]
    if not re.fullmatch("[0-9a-f]{40}", sha):
        raise ValueError(f"Invalid commit for {tag}")
    return sha


def version(value):
    if not isinstance(value, str) or not re.fullmatch(r"(?:0|[1-9]\d*)(?:\.(?:0|[1-9]\d*)){2}", value, re.ASCII):
        raise ValueError(f"Expected a stamped stable host version, got {value!r}")
    return tuple(map(int, value.split(".")))


def resolve():
    commit = published_commit(f"pluginsdk/{VERSION}")
    module = json.loads(command("go", "mod", "download", "-json", f"{MODULE}@{VERSION}"))
    record = json.loads((Path(module["Dir"]) / "sdk-release.json").read_text())
    if (module["Version"] != VERSION or record["schema_version"] != 1
            or record["sdk_version"] != VERSION[1:] or 1 not in record["api_versions"]):
        raise ValueError("Incompatible SDK release record for plugin API 1")
    floor = record["min_kandev_version"]
    host = record["host_release"]
    if not (version("0.109.0") < version(floor) <= version(host)):
        raise ValueError("Host minimum must exclude 0.109.0 and cannot exceed the SDK host")
    if published_commit(f"v{host}") != commit:
        raise ValueError("The SDK and stable host tags point to different commits")
    return commit, floor


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=["prepare", "verify"])
    args = parser.parse_args()
    os.environ.update(GOWORK="off", GOFLAGS="")
    project = json.loads(command("go", "mod", "edit", "-json"))
    if project.get("Replace"):
        raise ValueError("Stable requires published modules without replacements")
    pins = [dep["Version"] for dep in project["Require"] if dep["Path"] == MODULE]
    migrating = args.mode == "prepare" and pins == ["v0.9.0"]
    if not migrating and pins != [VERSION]:
        raise ValueError(f"Expected {MODULE}@{VERSION}")
    commit, floor = resolve()
    manifest = Path("manifest.yaml")
    pack = Path(".kandev-pack-ref")
    expected = f'min_kandev_version: "{floor}"'
    updated, count = re.subn(r'^min_kandev_version: "[0-9.]+"$', expected,
                             manifest.read_text(), flags=re.MULTILINE)
    if count != 1:
        raise ValueError("Expected one manifest minimum")
    if migrating:
        command("go", "mod", "edit", f"-require={MODULE}@{VERSION}")
        command("go", "mod", "tidy")
        manifest.write_text(updated)
        pack.write_text(commit + "\n")
    selected = json.loads(command("go", "list", "-m", "-json", MODULE))
    if selected["Version"] != VERSION or selected.get("Replace"):
        raise ValueError(f"Expected exact published dependency {MODULE}@{VERSION}")
    if manifest.read_text() != updated or pack.read_text().strip() != commit:
        raise ValueError("Release tag contains stale host minimum or packaging revision")
    print(f"Verified SDK {VERSION}, minimum Kandev {floor}, packaging revision {commit}")


if __name__ == "__main__":
    try:
        main()
    except (ValueError, KeyError, TypeError, OSError, subprocess.CalledProcessError) as error:
        sys.exit(f"Stable SDK check failed: {error}\nConfirm Kandev Stable and pluginsdk/{VERSION} "
                 "are published and available to Go. Use Build for development previews only.")
