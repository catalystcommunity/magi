#!/usr/bin/env python3
"""Tests of the generated Python clients in clients/python. The knowledge
operation was "assert", a keyword in Python: the generated client had
`def assert(...)`, and magi_knowledge did not import."""
import asyncio
import importlib
import os
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, "..", "clients", "python"))


class Transport:
    """Keeps the calls and answers with one claim."""

    def __init__(self, knowledge):
        self.k = knowledge
        self.calls = []

    def answer(self, service, method, req):
        self.calls.append((service, method, self.k.AssertClaimRequest.from_cbor(req)))
        return self.k.Claim(id="clm_1", subject="ent_me", relation="dentist", status="current", confidence=1.0, derived_from=[],
                            stale=False, supported=True, owners=[], readers=[], trust="own", created_ms=1, updated_ms=1,
                            value="Dr. Rivera").to_cbor()


class SyncTransport(Transport):
    def call(self, service, method, req):
        return self.answer(service, method, req)


class AsyncTransport(Transport):
    async def call(self, service, method, req):
        return self.answer(service, method, req)


class KnowledgeClientTest(unittest.TestCase):
    def setUp(self):
        self.k = importlib.import_module("magi_knowledge")

    def check(self, t, claim):
        self.assertEqual(claim.id, "clm_1")
        self.assertEqual(claim.value, "Dr. Rivera")
        self.assertEqual(len(t.calls), 1)
        service, method, req = t.calls[0]
        self.assertEqual((service, method), ("KnowledgeService", "assert-claim"))
        self.assertEqual((req.subject, req.relation, req.value), ("ent_me", "dentist", "Dr. Rivera"))

    def test_assert_claim(self):
        self.assertTrue(callable(getattr(self.k.KnowledgeClient, "assert_claim", None)), "KnowledgeClient has no assert_claim")
        t = SyncTransport(self.k)
        claim = self.k.KnowledgeClient(t).assert_claim(self.k.AssertClaimRequest(subject="ent_me", relation="dentist", value="Dr. Rivera"))
        self.check(t, claim)

    def test_async_assert_claim(self):
        self.assertTrue(callable(getattr(self.k.KnowledgeAsyncClient, "assert_claim", None)), "KnowledgeAsyncClient has no assert_claim")
        t = AsyncTransport(self.k)
        req = self.k.AssertClaimRequest(subject="ent_me", relation="dentist", value="Dr. Rivera")
        claim = asyncio.run(self.k.KnowledgeAsyncClient(t).assert_claim(req))
        self.check(t, claim)


if __name__ == "__main__":
    unittest.main()
