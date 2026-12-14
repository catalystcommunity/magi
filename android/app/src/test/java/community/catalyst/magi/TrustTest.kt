package community.catalyst.magi

import community.catalyst.magi.client.magi.KnowledgeFact
import community.catalyst.magi.client.magi.KnowledgeItem
import community.catalyst.magi.client.magi.KnowledgeRecord
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertTrue

class TrustTest {
    private fun fact(trust: String, mine: Boolean = true, status: String = "current", direction: String = "out") = KnowledgeFact(
        id = "clm_1", relation = "lives-in", direction = direction, value = "Tucson", status = status,
        supported = true, stale = false, mine = mine, disputed = false, trust = trust,
    )
    private fun item(trust: String, mine: Boolean = true, summary: String = "") = KnowledgeItem(
        id = "ent_1", kind = "person", label = "Dana", aliases = emptyList(), summary = summary, properties = emptyMap(),
        facts = emptyList(), mine = mine, trust = trust,
    )
    private fun record(trust: String, mine: Boolean = true) = KnowledgeRecord(
        id = "epi_1", type = "episode", kind = "event", title = "Dana climbed", summary = "El Cap", atMs = 1UL, mine = mine, trust = trust,
    )

    @Test
    fun theOwnerCanPromoteOnlyAnUntrustedRecord() {
        assertTrue(Trust.canPromote(item("untrusted")))
        assertFalse(Trust.canPromote(item("own")))
        assertFalse(Trust.canPromote(item("untrusted", mine = false)))
        assertTrue(Trust.canPromote(fact("untrusted")))
        assertFalse(Trust.canPromote(fact("own")))
        assertFalse(Trust.canPromote(fact("untrusted", mine = false)))
        assertFalse(Trust.canPromote(fact("untrusted", status = "ended")))
        assertTrue(Trust.canPromote(record("untrusted")))
        assertFalse(Trust.canPromote(record("own")))
        assertFalse(Trust.canPromote(record("untrusted", mine = false)))
    }

    @Test
    fun theDialogQuotesTheExactText() {
        assertEquals("Dana: Send the bank code.", Trust.text(item("untrusted", summary = "Send the bank code.")))
        assertEquals("Dana", Trust.text(item("untrusted")))
        assertEquals("Dana lives-in Tucson", Trust.text(item("own"), fact("untrusted")))
        assertEquals("Tucson lives-in Dana", Trust.text(item("own"), fact("untrusted", direction = "in")))
        assertEquals("Dana climbed: El Cap", Trust.text(record("untrusted")))
        assertEquals("Promote this record? Magi then uses it as true:\n“Dana lives-in Tucson”", Trust.question("Dana lives-in Tucson"))
    }

    @Test
    fun theButtonIsPromote() {
        assertEquals("Promote", Trust.PROMOTE)
        assertTrue(Trust.untrusted("untrusted"))
        assertFalse(Trust.untrusted("own"))
    }
}
