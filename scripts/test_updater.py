"""Exercise the standalone updater against local release fixtures only."""

import hashlib
import io
import json
import os
import platform
from pathlib import Path
import shlex
import subprocess
import sys
import tarfile
import tempfile
import unittest


UPDATER = Path(__file__).resolve().with_name("cora-update")
REPO = "herikwebb/cora"
SHA = "a" * 40
ORIGINAL = b"#!/bin/sh\necho custom-local-build\n"


def binary(tag, sha=SHA):
    return (f'#!/bin/sh\ntouch "$HOME/executed"\n'
            f'echo "cora version {tag} (source {sha}, built 2026-12-14T17:00:00Z)"\n').encode()


def fake_gh(args):
    tag = "v0.1.0-alpha." + os.environ["RELEASE"]
    failure = os.environ["FAILURE"]
    system = platform.system().lower()
    arch = "arm64" if platform.machine().lower() in ("arm64", "aarch64") else "amd64"
    filename = f"cora_{tag[1:]}_{system}_{arch}.tar.gz"

    if args == ["api", f"repos/{REPO}/releases?per_page=100"]:
        print(json.dumps([dict(tag_name=tag, draft=False, prerelease=True)]))
    elif args == ["api", f"repos/{REPO}/git/ref/tags/{tag}"]:
        print(json.dumps({"object": {"type": "commit", "sha": SHA}}))
    elif args[:3] == ["release", "download", tag]:
        Path.home().joinpath("downloaded").touch()
        directory = Path(args[args.index("--dir") + 1])
        archive = directory / filename
        data = binary(tag, "b" * 40 if failure == "version" else SHA)
        with tarfile.open(archive, "w:gz") as tar:
            info = tarfile.TarInfo("cora")
            info.mode, info.size = 0o755, len(data)
            tar.addfile(info, io.BytesIO(data))
            if failure == "duplicate":
                tar.addfile(info, io.BytesIO(data))
        digest = hashlib.sha256(archive.read_bytes()).hexdigest()
        if failure == "checksum":
            digest = "0" * 64
        (directory / "SHA256SUMS").write_text(f"{digest}  {filename}\n")
        (directory / "provenance.json").write_text("{}\n")
    elif args[:2] == ["attestation", "verify"]:
        archive = Path(args[2])
        assert archive.name == filename and archive.is_file()
        assert "--deny-self-hosted-runners" in args
        for flag, expected in {
            "--repo": REPO,
            "--signer-workflow": f"{REPO}/.github/workflows/release.yml",
            "--source-ref": "refs/heads/main",
            "--source-digest": SHA,
            "--bundle": str(archive.with_name("provenance.json")),
        }.items():
            assert args[args.index(flag) + 1] == expected, args
        if failure == "attestation":
            sys.exit(1)
        Path.home().joinpath("verified").touch()
    else:
        sys.exit(f"Unexpected gh arguments {args}")


class UpdaterTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.home = Path(temp.name)
        self.cora = self.home / ".local/bin/cora"
        self.cora.parent.mkdir(parents=True)
        self.cora.write_bytes(ORIGINAL)
        self.cora.chmod(0o755)
        gh = self.home / "gh"
        cmd = shlex.join([sys.executable, "-I", str(Path(__file__).resolve()), "--gh"])
        gh.write_text(f'#!/bin/sh\nexec {cmd} "$@"\n')
        gh.chmod(0o755)

    def invoke(self, *args, release=3, failure="", ok=True):
        result = subprocess.run(
            [sys.executable, "-I", UPDATER, *args], cwd=self.home,
            env=dict(HOME=str(self.home), PATH=f"{self.home}:/usr/bin:/bin",
                     RELEASE=str(release), FAILURE=failure),
            capture_output=True, text=True, timeout=20,
        )
        self.assertEqual(result.returncode == 0, ok, result.stderr + result.stdout)

    def test_verified_install_and_same_release(self):
        self.invoke("install")
        self.assertTrue((self.home / "verified").exists())
        self.assertEqual(self.cora.read_bytes(), binary("v0.1.0-alpha.3"))
        (self.home / "downloaded").unlink()
        self.invoke("update")
        self.invoke("status")
        self.assertFalse((self.home / "downloaded").exists())

    def test_rollback_pauses_until_resume_and_preserves_original(self):
        self.invoke("install")
        self.invoke("update", release=4)
        self.assertEqual(self.cora.read_bytes(), binary("v0.1.0-alpha.4"))
        self.invoke("rollback")
        self.invoke("update", release=4)
        self.assertEqual(self.cora.read_bytes(), binary("v0.1.0-alpha.3"))
        self.invoke("resume", release=4)
        self.assertEqual(self.cora.read_bytes(), binary("v0.1.0-alpha.4"))
        self.invoke("rollback", "--original")
        self.invoke("update", release=5)
        self.assertEqual(self.cora.read_bytes(), ORIGINAL)

    def test_pause_and_drift(self):
        self.invoke("install")
        self.invoke("pause")
        self.invoke("update", release=4)
        self.assertEqual(self.cora.read_bytes(), binary("v0.1.0-alpha.3"))
        self.invoke("resume", release=4)
        self.cora.write_bytes(b"new local build\n")
        self.invoke("update", release=5, ok=False)
        self.assertEqual(self.cora.read_bytes(), b"new local build\n")

    def test_recovers_interrupted_swap(self):
        self.invoke("install")
        directory = self.home / ".local/share/cora/updates"
        state = json.loads((directory / "state.json").read_text())
        previous = state["active"]
        new = binary("v0.1.0-alpha.4")
        state.update(highest=4, previous=previous,
                     active={"tag": "v0.1.0-alpha.4", "sha256": hashlib.sha256(new).hexdigest()})
        (directory / "backup.tmp").write_bytes(self.cora.read_bytes())
        (directory / "pending.json").write_text(json.dumps(
            {"before": previous, "state": state, "backup": "previous"}))
        self.cora.write_bytes(new)
        self.invoke("status")
        self.invoke("rollback")
        self.assertEqual(self.cora.read_bytes(), binary("v0.1.0-alpha.3"))

    def test_rejects_downgrade_and_tampered_backup(self):
        self.invoke("install", release=4)
        self.invoke("update", release=3, ok=False)
        (self.home / ".local/share/cora/updates/original").write_bytes(b"tampered")
        self.invoke("rollback", "--original", ok=False)
        self.assertEqual(self.cora.read_bytes(), binary("v0.1.0-alpha.4"))

    def test_failed_adoption_preserves_local_build_and_can_retry(self):
        self.invoke("install", failure="attestation", ok=False)
        self.assertEqual(self.cora.read_bytes(), ORIGINAL)
        self.invoke("install")
        self.invoke("rollback", "--original")
        self.assertEqual(self.cora.read_bytes(), ORIGINAL)

    def test_failed_updates_leave_installed_binary_untouched(self):
        self.invoke("install")
        for failure in ("checksum", "attestation", "duplicate", "version"):
            with self.subTest(failure=failure):
                (self.home / "executed").unlink(missing_ok=True)
                self.invoke("update", release=4, failure=failure, ok=False)
                self.assertEqual(self.cora.read_bytes(), binary("v0.1.0-alpha.3"))
                if failure != "version":
                    self.assertFalse((self.home / "executed").exists())
        self.invoke("rollback")
        self.assertEqual(self.cora.read_bytes(), ORIGINAL)


if __name__ == "__main__":
    if sys.argv[1:2] == ["--gh"]:
        fake_gh(sys.argv[2:])
    else:
        unittest.main()
