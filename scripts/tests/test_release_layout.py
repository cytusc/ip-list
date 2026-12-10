"""Offline smoke tests: run the real packager and deployer's unprivileged --verify path."""
import hashlib
import io
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
SHA = "a" * 40
TARGETS = ("linux-amd64", "linux-arm64", "darwin-amd64", "darwin-arm64", "windows-amd64.exe", "windows-arm64.exe")


def bash_exe():
    if os.name == "nt":
        git = shutil.which("git")
        if git:
            candidate = Path(git).resolve().parents[1] / "bin" / "bash.exe"
            if candidate.is_file():
                return str(candidate)
    return shutil.which("bash")


def put(root, name, data=b"fixture\n"):
    dest = root / name
    dest.parent.mkdir(parents=True, exist_ok=True)
    dest.write_bytes(data)
    return dest


def checksum(archive):
    digest = hashlib.sha256(archive.read_bytes()).hexdigest()
    archive.with_suffix(archive.suffix + ".sha256").write_bytes((digest + "  " + archive.name + "\n").encode())


@unittest.skipUnless(bash_exe(), "bash required")
class ReleaseLayoutTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        for name in ("scripts/ci/package-release.sh", "scripts/deploy-release.sh", "scripts/daily-maintenance.sh",
                     "scripts/cleanup-deployments.py", "scripts/capacity_guard.py", "scripts/install-nightly.py", "scripts/db-diagnostics.py",
                     "scripts/latency-probe/install.sh", "scripts/latency-probe/install.ps1",
                     "scripts/systemd/ip-list-web.service", "scripts/systemd/ip-list-worker.service",
                     "scripts/systemd/ip-list-db-diagnostics.service"):
            put(self.root, name, (ROOT / name).read_bytes().replace(b"\r\n", b"\n"))
        for path in ("backend/internal/ipguard/schema.sql", "backend/internal/ipguard/bootstrap.go",
                     "backend/internal/ipguard/web.go", "out/index.html", "out/login/index.html", "out/_next/static/a.js"):
            put(self.root, path)
        for path in ("bin/control", "bin/ipguard-worker"):
            put(self.root, path, b"#!/bin/sh\nexit 0\n").chmod(0o755)
        for target in TARGETS:
            for ext in ("", ".gz"):
                put(self.root, "bin/latency-probe/latency-probe-" + target + ext)
        self.filename = f"ip-list-{SHA}.tar.gz"
        self.archive = self.root / "dist" / self.filename

    def cmd(self, *args, success=True):
        result = subprocess.run([bash_exe(), *args], cwd=self.root, capture_output=True,
                                env={**os.environ, "RELEASE_SHA": SHA}, text=True, errors="replace", timeout=60)
        if success:
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        else:
            self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        return result.stdout + result.stderr

    def pack(self, **kwargs):
        return self.cmd("scripts/ci/package-release.sh", **kwargs)

    def verify(self, **kwargs):
        return self.cmd("scripts/deploy-release.sh", "--verify", SHA, "dist/" + self.filename, **kwargs)

    def test_public_scope_and_six_probe_downloads(self):
        put(self.root, "scripts/latency-probe/internal-notes.txt")
        put(self.root, "bin/latency-probe/developer-copy")
        self.pack()
        self.assertIn("Verified release", self.verify())
        with tarfile.open(self.archive) as tar:
            names = {m.name.removeprefix("./") for m in tar.getmembers() if m.isfile()}
            self.assertEqual({p for p in names if p.startswith("out/")},
                             {"out/index.html", "out/login/index.html", "out/_next/static/a.js"})
            self.assertEqual({p for p in names if p.startswith("bin/latency-probe/")},
                             {"bin/latency-probe/latency-probe-" + t + e for t in TARGETS for e in ("", ".gz")})
            self.assertEqual({p for p in names if p.startswith("scripts/latency-probe/")},
                             {"scripts/latency-probe/install.sh", "scripts/latency-probe/install.ps1"})
            self.assertIn("scripts/systemd/ip-list-web.service", names)

    def test_reject_private_export(self):
        put(self.root, "out/scripts/deploy-release.sh")
        self.assertIn("Private release path", self.pack(success=False))

    def test_reject_missing_probe(self):
        (self.root / "bin/latency-probe/latency-probe-windows-arm64.exe.gz").unlink()
        self.pack(success=False)

    def test_reject_bad_checksum(self):
        self.pack()
        with self.archive.open("ab") as f:
            f.write(b"modified")
        self.assertIn("SHA-256 mismatch", self.verify(success=False))

    def test_reject_links_and_old_flat_artifact(self):
        self.archive.parent.mkdir()
        for name, kind, diagnostic in (("out/asset", tarfile.SYMTYPE, "Unexpected archive member"),
                                       ("index.html", tarfile.REGTYPE, "flat legacy artifacts")):
            with self.subTest(name=name):
                entry = tarfile.TarInfo(name)
                entry.type = kind
                if kind == tarfile.SYMTYPE:
                    entry.linkname = "index.html"
                with tarfile.open(self.archive, "w:gz") as tar:
                    tar.addfile(entry, io.BytesIO(b"") if entry.isreg() else None)
                checksum(self.archive)
                self.assertIn(diagnostic, self.verify(success=False))
