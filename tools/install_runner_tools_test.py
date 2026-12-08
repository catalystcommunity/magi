#!/usr/bin/env python3
"""Tests of the browser of tools/install-runner-tools.sh, and of the line of
tools/check.sh that tells whether the browser tests run.

The script runs with bash, as on a runner. Fakes on PATH replace uname,
curl, and ldd. Fake runner tools answer the version checks of the other
tools, so the script installs only the browser."""
import hashlib
import os
import re
import stat
import subprocess
import tempfile
import unittest
import zipfile

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPT = os.path.join(HERE, "install-runner-tools.sh")
ZIP = "chrome-headless-shell-linux64.zip"


def put(path, text, mode=0o755):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w") as f:
        f.write(text)
    os.chmod(path, mode)


def system_bin(dest, without):
    """dest gets a link to each program of PATH except the names in without."""
    os.makedirs(dest, exist_ok=True)
    for d in os.environ["PATH"].split(os.pathsep):
        if not os.path.isdir(d):
            continue
        for name in os.listdir(d):
            p = os.path.join(d, name)
            if name in without or os.path.lexists(os.path.join(dest, name)) or not os.access(p, os.X_OK):
                continue
            os.symlink(p, os.path.join(dest, name))
    return dest


class Browser(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        t = self.tmp.name
        self.tools = os.path.join(t, "tools")
        self.fake = os.path.join(t, "fake")
        self.curl_log = os.path.join(t, "curl.log")
        self.ldd = os.path.join(t, "ldd.txt")
        put(self.ldd, "\tlinux-vdso.so.1 (0x00007ffd)\n\tlibnss3.so => /usr/lib/libnss3.so (0x00007f01)\n", 0o644)
        # The zip of Chrome for Testing: one directory with the browser.
        self.zip = os.path.join(t, ZIP)
        with zipfile.ZipFile(self.zip, "w") as z:
            info = zipfile.ZipInfo("chrome-headless-shell-linux64/chrome-headless-shell")
            info.external_attr = (stat.S_IFREG | 0o755) << 16
            z.writestr(info, "#!/bin/sh\necho 'Google Chrome for Testing 158.0.8127.107'\n")
            z.writestr("chrome-headless-shell-linux64/LICENSE", "license\n")
        with open(self.zip, "rb") as f:
            self.zip_sha = hashlib.sha256(f.read()).hexdigest()
        put(os.path.join(self.fake, "uname"), '#!/bin/sh\ncase $1 in -s) echo "$FAKE_OS" ;; -m) echo "$FAKE_MACHINE" ;; esac\n')
        put(os.path.join(self.fake, "ldd"), '#!/bin/sh\ncat "$FAKE_LDD"\n')
        # curl serves only the zip of the browser: a download of an other
        # tool fails the test.
        put(os.path.join(self.fake, "curl"), """#!/bin/sh
out=""; url=""
while [ $# -gt 0 ]; do case $1 in -o) out=$2; shift 2 ;; -*) shift ;; *) url=$1; shift ;; esac; done
echo "$url" >> "$CURL_LOG"
case $url in */chrome-headless-shell-linux64.zip) cp "$FAKE_ZIP" "$out" ;; *) echo "no fake for $url" >&2; exit 22 ;; esac
""")
        # The other runner tools are there, at the versions of the script.
        for path, text in {
            "go/bin/go": "echo 'go version go9.9.9 linux/amd64'",
            "cargo/bin/cargo": "echo 'cargo 9.9.9'",
            "cargo/bin/rustup": "echo wasm32-wasip2",
            "python/bin/python3": "echo 'Python 3.13.18'",
            "csilgen/lib/csilgen": "echo 'csilgen 9.9.9'",
            "postgres/bin/postgres": "echo 'postgres (PostgreSQL) 99.1'",
            "vm/cloud-hypervisor": "echo 'cloud-hypervisor v99.0'",
            "vm/virtiofsd": "echo 'virtiofsd 1'",
        }.items():
            put(os.path.join(self.tools, path), "#!/bin/sh\n" + text + "\n")

    def tearDown(self):
        self.tmp.cleanup()

    def run_script(self, os_name="Linux", machine="x86_64", path=None, **env):
        e = {
            "HOME": self.tmp.name, "TOOLS": self.tools, "PATH": self.fake + os.pathsep + (path or os.environ["PATH"]),
            "FAKE_OS": os_name, "FAKE_MACHINE": machine, "FAKE_LDD": self.ldd, "FAKE_ZIP": self.zip, "CURL_LOG": self.curl_log,
            "GO_VERSION": "9.9.9", "CSILGEN_VERSION": "9.9.9", "PG_VERSION": "99.1.0", "CH_VERSION": "v99.0", "CHS_SHA": self.zip_sha,
        }
        e.update(env)
        return subprocess.run(["bash", SCRIPT], env=e, capture_output=True, text=True, timeout=120)

    def downloads(self):
        if not os.path.exists(self.curl_log):
            return []
        with open(self.curl_log) as f:
            return f.read().split()

    def browser(self):
        return os.path.join(self.tools, "browser", "chrome")

    def assert_installed(self, r):
        self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
        self.assertEqual(os.readlink(self.browser()), "chrome-headless-shell-linux64/chrome-headless-shell")
        self.assertTrue(os.access(self.browser(), os.X_OK))
        with open(os.path.join(self.tools, "browser", "VERSION")) as f:
            self.assertEqual(f.read(), "158.0.8127.107\n")
        self.assertIn("installed chrome-headless-shell 158.0.8127.107", r.stdout)
        self.assertIn("browser " + self.browser() + ": Google Chrome for Testing 158.0.8127.107", r.stdout)

    def test_linux_amd64_installs_the_headless_shell_once(self):
        r = self.run_script()
        self.assert_installed(r)
        self.assertEqual(self.downloads(), [
            "https://storage.googleapis.com/chrome-for-testing-public/158.0.8127.107/linux64/chrome-headless-shell-linux64.zip"])
        self.assertNotIn("shared libraries", r.stderr)
        # A second run does not download it again.
        r = self.run_script()
        self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
        self.assertEqual(len(self.downloads()), 1)
        self.assertNotIn("installed chrome-headless-shell", r.stdout)

    def test_a_new_version_replaces_the_browser(self):
        self.assert_installed(self.run_script())
        r = self.run_script(CHS_VERSION="159.0.1.2")
        self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
        self.assertEqual(len(self.downloads()), 2)
        self.assertIn("/159.0.1.2/linux64/", self.downloads()[1])
        with open(os.path.join(self.tools, "browser", "VERSION")) as f:
            self.assertEqual(f.read(), "159.0.1.2\n")

    def test_a_wrong_checksum_stops_the_install(self):
        r = self.run_script(CHS_SHA="0" * 64)
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("checksum mismatch for " + ZIP, r.stderr)
        self.assertFalse(os.path.lexists(self.browser()))

    def test_missing_libraries_are_named_with_their_packages(self):
        put(self.ldd, "\tlinux-vdso.so.1 (0x00007ffd)\n"
                      "\tlibnss3.so => /usr/lib/libnss3.so (0x00007f01)\n"
                      "\tlibgbm.so.1 => not found\n"
                      "\tlibasound.so.2 => not found\n"
                      "\tlibcups.so.2 => /opt/no-such-dir/libcups.so.2 (0x00007f02)\n"
                      "\tlibfoo.so.1 => not found\n"
                      "\t/lib64/ld-linux-x86-64.so.2 (0x00007f03)\n", 0o644)
        r = self.run_script()
        self.assert_installed(r)
        lines = r.stderr.splitlines()
        for want in [
            "  libgbm.so.1: not found (Arch: mesa, Debian: libgbm1)",
            "  libasound.so.2: not found (Arch: alsa-lib, Debian: libasound2)",
            "  libcups.so.2: /opt/no-such-dir/libcups.so.2 is outside /usr (Arch: libcups, Debian: libcups2)",
            "  libfoo.so.1: not found (package not known: find the package that has libfoo.so.1)",
            "  Arch:   sudo pacman -S --needed mesa alsa-lib libcups",
            "  Debian: sudo apt-get install libgbm1 libasound2 libcups2",
        ]:
            self.assertIn(want, lines, r.stderr)
        # A library in /usr resolves in a task VM: it is not named.
        self.assertNotIn("libnss3", r.stderr)
        self.assertNotIn("ld-linux", r.stderr)

    def test_without_unzip_python_extracts_the_browser(self):
        path = system_bin(os.path.join(self.tmp.name, "sysbin"), {"unzip"})
        r = self.run_script(path=path)
        self.assert_installed(r)

    def test_linux_arm64_links_the_chromium_of_the_system(self):
        chromium = os.path.join(self.tmp.name, "usr", "bin", "chromium")
        put(chromium, "#!/bin/sh\necho 'Chromium 140.0'\n")
        systems = os.path.join(self.tmp.name, "none") + ":" + chromium
        r = self.run_script(machine="aarch64", SYSTEM_BROWSERS=systems)
        self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
        self.assertEqual(os.readlink(self.browser()), chromium)
        self.assertIn("is the Chromium of the system, " + chromium, r.stdout)
        self.assertIn(": Chromium 140.0", r.stdout)
        self.assertEqual(self.downloads(), [])
        # A second run keeps the link and says nothing new.
        r = self.run_script(machine="aarch64", SYSTEM_BROWSERS=systems)
        self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
        self.assertNotIn("is the Chromium of the system", r.stdout)
        # When that Chromium is removed, the link goes too.
        os.remove(chromium)
        r = self.run_script(machine="aarch64", SYSTEM_BROWSERS=systems)
        self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
        self.assertFalse(os.path.lexists(self.browser()))

    def test_no_browser_skips_with_a_note(self):
        for os_name, machine, name in [("Linux", "aarch64", "linux/arm64"), ("Darwin", "arm64", "darwin/arm64")]:
            with self.subTest(name):
                r = self.run_script(os_name, machine, SYSTEM_BROWSERS=os.path.join(self.tmp.name, "none"))
                self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
                self.assertIn("browser: not installed. There is no chrome-headless-shell for " + name, r.stdout)
                self.assertIn("browser: none (the browser tests of the web client skip)", r.stdout)
                self.assertFalse(os.path.lexists(self.browser()))
                self.assertEqual(self.downloads(), [])


class CheckBrowserLine(unittest.TestCase):
    """The line of tools/check.sh: the function browser_tests of the script,
    run with bash and the flags of check.sh."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        with open(os.path.join(HERE, "check.sh")) as f:
            m = re.search(r"^browser_tests\(\) \{\n.*?^\}\n", f.read(), re.S | re.M)
        self.assertIsNotNone(m, "no function browser_tests in tools/check.sh")
        self.func = m.group(0)
        # No browser of the host: the programs of PATH without the names
        # that the function looks for.
        self.path = system_bin(os.path.join(self.tmp.name, "sysbin"),
                               {"chromium", "chromium-browser", "google-chrome-stable", "google-chrome"})
        self.bin = os.path.join(self.tmp.name, "bin")
        os.makedirs(self.bin)

    def tearDown(self):
        self.tmp.cleanup()

    def line(self, **env):
        e = {"PATH": self.bin + os.pathsep + self.path, "HOME": self.tmp.name}
        e.update(env)
        r = subprocess.run(["bash", "-c", "set -uo pipefail\n" + self.func + "browser_tests\n"], env=e,
                           capture_output=True, text=True, timeout=60)
        self.assertEqual(r.returncode, 0, r.stderr)
        return r.stdout.strip()

    def test_lines(self):
        self.assertEqual(self.line(MAGI_TEST_BROWSER="/tools/browser/chrome"), "browser tests: run (/tools/browser/chrome)")
        self.assertEqual(self.line(MAGI_TEST_BROWSER="/tools/browser/chrome", MAGI_REQUIRE_BROWSER="1"),
                         "browser tests: run and required (/tools/browser/chrome; MAGI_REQUIRE_BROWSER=1: a skip fails)")
        self.assertEqual(self.line(MAGI_REQUIRE_BROWSER="1"),
                         "browser tests: required, but there is no browser: they fail (MAGI_REQUIRE_BROWSER=1; set MAGI_TEST_BROWSER)")
        skipped = ("browser tests: skipped, they did not run (no Chromium or Chrome; set MAGI_TEST_BROWSER, "
                   "or run tools/install-runner-tools.sh on the runner)")
        self.assertEqual(self.line(), skipped)
        # A wrapper whose browser is not there (a Chrome in /opt, in a task VM).
        put(os.path.join(self.bin, "google-chrome-stable"), "#!/bin/sh\nexec /opt/no-such-dir/chrome \"$@\"\n")
        self.assertEqual(self.line(), skipped)
        put(os.path.join(self.bin, "chromium"), "#!/bin/sh\necho 'Chromium 140.0'\n")
        self.assertEqual(self.line(), "browser tests: run (" + os.path.join(self.bin, "chromium") + ")")


if __name__ == "__main__":
    unittest.main()
