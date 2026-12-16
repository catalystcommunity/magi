#!/usr/bin/env python3
"""Checks the pinned copy of the linkchain contract (contracts/linkchain.csil).

Linkchain owns its contract. Magi keeps a copy only to generate the
TypeScript and Kotlin clients (tools/gen.sh). A change by hand makes clients
that do not agree with linkchain, and tools/gen-check.sh cannot see it: the
generated code agrees with the edited copy. So the copy has a header that
names the linkchain commit, and contracts/linkchain.csil.sha256 has the
SHA-256 of the lines after the header and the same commit.

To take a new contract: put the header and the new file of linkchain in
contracts/linkchain.csil, change the commit in the header, and write the
line that `tools/pinned_contract_test.py --line` prints to
contracts/linkchain.csil.sha256. Then run tools/gen.sh.
"""
import glob
import hashlib
import os
import re
import subprocess
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
CONTRACT = os.path.join(HERE, "..", "contracts", "linkchain.csil")
SUM = CONTRACT + ".sha256"
COMMIT_RE = re.compile(r"linkchain commit ([0-9a-f]{7,40})\b")
SUM_RE = re.compile(r"^([0-9a-f]{64})  linkchain commit ([0-9a-f]{7,40})\n?$")


def split(text):
    """The header (the first lines that start with ";", up to an empty line) and the body after it."""
    lines = text.split("\n")
    n = 0
    while n < len(lines) and lines[n].startswith(";"):
        n += 1
    if n == 0 or n >= len(lines) or lines[n] != "":
        return None, text
    return "\n".join(lines[:n]), "\n".join(lines[n + 1:])


def problems(text, sumline):
    """What is wrong with the copy text and the line of its .sha256 file."""
    header, body = split(text)
    if header is None:
        return ["no header: the copy must start with ; lines that name the linkchain commit, and an empty line"]
    m = COMMIT_RE.search(header)
    if not m:
        return ["the header names no linkchain commit (\"linkchain commit <hash>\")"]
    s = SUM_RE.match(sumline)
    if not s:
        return ["contracts/linkchain.csil.sha256 is not \"<sha256>  linkchain commit <hash>\""]
    out = []
    if s.group(2) != m.group(1):
        out.append(f"the header names commit {m.group(1)}, the .sha256 file {s.group(2)}")
    got = hashlib.sha256(body.encode("utf-8")).hexdigest()
    if got != s.group(1):
        out.append(f"the body has SHA-256 {got}, not {s.group(1)}: a change by hand. Copy the contract of linkchain again")
    return out


def upstream(commit):
    """The contract of linkchain at commit from the Go module cache, or None."""
    try:
        cache = subprocess.run(["go", "env", "GOMODCACHE"], capture_output=True, text=True, check=True).stdout.strip()
    except (OSError, subprocess.CalledProcessError):
        return None
    for d in sorted(glob.glob(os.path.join(cache, "github.com", "catalystcommunity", f"linkchain@v0.0.0-*-{commit}*"))):
        p = os.path.join(d, "contracts", "linkchain.csil")
        if os.path.isfile(p):
            with open(p, encoding="utf-8") as f:
                return f.read()
    return None


def read(p):
    with open(p, encoding="utf-8") as f:
        return f.read()


class PinnedContractTest(unittest.TestCase):
    def test_copy_is_not_edited(self):
        self.assertEqual(problems(read(CONTRACT), read(SUM)), [])

    def test_copy_is_the_file_of_linkchain(self):
        text = read(CONTRACT)
        header, body = split(text)
        self.assertIsNotNone(header)
        commit = COMMIT_RE.search(header).group(1)
        want = upstream(commit)
        if want is None:
            self.skipTest(f"linkchain commit {commit} is not in the Go module cache")
        self.assertEqual(body, want)

    def test_finds_an_edit(self):
        text, line = read(CONTRACT), read(SUM)
        edited = text.replace("client: text,", "client: text, ? extra: text,", 1)
        self.assertNotEqual(edited, text)
        got = problems(edited, line)
        self.assertEqual(len(got), 1, got)
        self.assertIn("a change by hand", got[0])

    def test_finds_a_missing_or_other_commit(self):
        text, line = read(CONTRACT), read(SUM)
        header, body = split(text)
        self.assertIn("no linkchain commit", problems(COMMIT_RE.sub("linkchain main", text), line)[0])
        self.assertIn("no header", problems(body, line)[0])
        other = re.sub(r"commit [0-9a-f]+", "commit 0123456", line)
        self.assertIn("names commit", problems(text, other)[0])


if __name__ == "__main__":
    if sys.argv[1:] == ["--line"]:
        header, body = split(read(CONTRACT))
        m = COMMIT_RE.search(header or "")
        if not m:
            sys.exit("contracts/linkchain.csil: the header names no linkchain commit")
        print(f"{hashlib.sha256(body.encode('utf-8')).hexdigest()}  linkchain commit {m.group(1)}")
        sys.exit(0)
    unittest.main()
