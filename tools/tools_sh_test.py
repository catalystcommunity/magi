#!/usr/bin/env python3
"""Tests of tools.sh in the repository root.

Each test runs a copy of the script in a temporary root, through its
shebang, as a person runs it. A fake go on PATH records its call and
writes the output file, so the tests do not compile the CLI."""
import os
import shutil
import stat
import subprocess
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPT = os.path.join(os.path.dirname(HERE), "tools.sh")
COMMANDS = ["build-cli", "help"]

FAKE_GO = """#!/usr/bin/env bash
set -eu
{ echo "cwd=$PWD"; echo "GOWORK=${GOWORK-unset}"; printf 'arg=%s\\n' "$@"; } > "$GO_LOG"
out=
while [ $# -gt 0 ]; do
  if [ "$1" = -o ]; then out=$2; fi
  shift
done
printf '#!/bin/sh\\necho fake\\n' > "$out"
chmod +x "$out"
"""


class ToolsSh(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        # realpath: the script prints the path that pwd gives.
        t = os.path.realpath(self.tmp.name)
        self.root = os.path.join(t, "repo")
        os.makedirs(os.path.join(self.root, "magi", "cmd", "magi"))
        self.script = os.path.join(self.root, "tools.sh")
        shutil.copy2(SCRIPT, self.script)
        fake = os.path.join(t, "fake")
        os.makedirs(fake)
        go = os.path.join(fake, "go")
        with open(go, "w") as f:
            f.write(FAKE_GO)
        os.chmod(go, 0o755)
        self.go_log = os.path.join(t, "go.log")
        self.env = dict(os.environ, PATH=fake + os.pathsep + os.environ["PATH"], GO_LOG=self.go_log)
        self.env.pop("GOWORK", None)

    def tearDown(self):
        self.tmp.cleanup()

    def run_script(self, *args, cwd=None):
        # Another directory: the script must find its root by itself.
        return subprocess.run([self.script, *args], cwd=cwd or self.tmp.name, env=self.env,
                              capture_output=True, text=True)

    def test_script_is_executable(self):
        self.assertTrue(os.stat(SCRIPT).st_mode & stat.S_IXUSR)

    def assert_help(self, text):
        self.assertIn("Usage: ./tools.sh <command>", text)
        for c in COMMANDS:
            self.assertRegex(text, r"(?m)^  " + c + " ")
        # The help is the comment without its marks, not the code of the script.
        self.assertNotIn("#", text)
        self.assertNotIn("set -euo", text)

    def test_help(self):
        p = self.run_script("help")
        self.assertEqual(p.returncode, 0, p.stderr)
        self.assert_help(p.stdout)
        self.assertEqual(p.stderr, "")

    def test_no_argument_prints_help(self):
        p = self.run_script()
        self.assertEqual(p.returncode, 0, p.stderr)
        self.assertEqual(p.stdout, self.run_script("help").stdout)

    def test_unknown_command(self):
        p = self.run_script("no-such-command")
        self.assertEqual(p.returncode, 2)
        self.assertEqual(p.stdout, "")
        self.assertIn("unknown command: no-such-command", p.stderr)
        self.assert_help(p.stderr)
        self.assertFalse(os.path.exists(self.go_log))

    def test_build_cli(self):
        p = self.run_script("build-cli")
        self.assertEqual(p.returncode, 0, p.stderr)
        binary = os.path.join(self.root, "bin", "magi")
        self.assertEqual(p.stdout, binary + "\n")
        self.assertTrue(os.access(binary, os.X_OK))
        with open(self.go_log) as f:
            log = f.read().splitlines()
        self.assertEqual(log, [
            "cwd=" + os.path.join(self.root, "magi"),
            "GOWORK=off",
            "arg=build",
            "arg=-buildvcs=false",
            "arg=-o",
            "arg=" + binary,
            "arg=./cmd/magi",
        ])

    def test_build_cli_fails_when_go_fails(self):
        with open(os.path.join(os.path.dirname(self.go_log), "fake", "go"), "w") as f:
            f.write("#!/bin/sh\necho 'compile error' >&2\nexit 1\n")
        p = self.run_script("build-cli")
        self.assertNotEqual(p.returncode, 0)
        self.assertIn("compile error", p.stderr)
        self.assertEqual(p.stdout, "")


if __name__ == "__main__":
    unittest.main()
