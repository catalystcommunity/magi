#!/usr/bin/env python3
"""Checks that no operation in contracts/*.csil has a name that is a
keyword in a language of a generated client: Python, Go, TypeScript, or
Kotlin. The knowledge operation "assert" gave `def assert(...)` in the
Python client, and the package did not import."""
import glob
import keyword
import os
import re
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
CONTRACTS = os.path.join(HERE, "..", "contracts")

GO = {"break", "case", "chan", "const", "continue", "default", "defer", "else", "fallthrough", "for", "func", "go", "goto", "if",
      "import", "interface", "map", "package", "range", "return", "select", "struct", "switch", "type", "var"}
# The reserved words of ECMAScript, with the words that strict mode and
# modules reserve.
TYPESCRIPT = {"await", "break", "case", "catch", "class", "const", "continue", "debugger", "default", "delete", "do", "else", "enum",
              "export", "extends", "false", "finally", "for", "function", "if", "implements", "import", "in", "instanceof",
              "interface", "let", "new", "null", "package", "private", "protected", "public", "return", "static", "super", "switch",
              "this", "throw", "true", "try", "typeof", "var", "void", "while", "with", "yield"}
# The hard keywords. A soft or modifier keyword is a valid name.
KOTLIN = {"as", "break", "class", "continue", "do", "else", "false", "for", "fun", "if", "in", "interface", "is", "null", "object",
          "package", "return", "super", "this", "throw", "true", "try", "typealias", "typeof", "val", "var", "when", "while"}


def words(op):
    return re.split(r"[-_]", op.lower())


# Each generator makes a method name of its own form from the operation
# name. Go methods are exported, so "select" is the method Select there.
LANGUAGES = [
    ("Python", set(keyword.kwlist), lambda op: "_".join(words(op))),
    ("Go", GO, lambda op: "".join(w.capitalize() for w in words(op))),
    ("TypeScript", TYPESCRIPT, lambda op: words(op)[0] + "".join(w.capitalize() for w in words(op)[1:])),
    ("Kotlin", KOTLIN, lambda op: words(op)[0] + "".join(w.capitalize() for w in words(op)[1:])),
]


def operations(text):
    """The operation names of each service of a contract."""
    ops = []
    for m in re.finditer(r"^service\s+\w+\s*\{(.*?)^\}", text, re.S | re.M):
        for line in m.group(1).splitlines():
            line = line.split(";", 1)[0].strip()
            if not line:
                continue
            op = re.match(r"([A-Za-z][\w-]*)\s*:", line)
            if not op:
                # A line of an unknown form could hide an operation.
                raise ValueError(f"not an operation: {line!r}")
            ops.append(op.group(1))
    return ops


def keyword_names(text):
    """(operation, language, method name) for each method name that is a keyword."""
    return [(op, lang, name(op)) for op in operations(text) for lang, kws, name in LANGUAGES if name(op) in kws]


class ContractNamesTest(unittest.TestCase):
    def test_no_operation_is_a_keyword(self):
        paths = sorted(glob.glob(os.path.join(CONTRACTS, "*.csil")))
        self.assertTrue(paths, "no contracts")
        found = 0
        for p in paths:
            with open(p, encoding="utf-8") as f:
                text = f.read()
            found += len(operations(text))
            self.assertEqual(keyword_names(text), [], os.path.basename(p))
        self.assertGreater(found, 0, "no operations in the contracts")
        with open(os.path.join(CONTRACTS, "knowledge.csil"), encoding="utf-8") as f:
            self.assertIn("assert-claim", operations(f.read()))

    def test_finds_keywords(self):
        text = """
service S {
  ;;; A note.
  assert: AssertRequest -> Claim,
  put-entity: PutEntityRequest -> Entity, ; a comment
  for-each: A -> B,
  when: A -> B,
  delete: A -> B,
  select: A -> B,
}
"""
        self.assertEqual(keyword_names(text), [
            ("assert", "Python", "assert"),
            ("when", "Kotlin", "when"),
            ("delete", "TypeScript", "delete"),
        ])

    def test_unknown_line(self):
        with self.assertRaisesRegex(ValueError, "not an operation: 'assert AssertRequest -> Claim,'"):
            operations("service S {\n  assert AssertRequest -> Claim,\n}\n")


if __name__ == "__main__":
    unittest.main()
