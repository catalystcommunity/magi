package community.catalyst.magi

import community.catalyst.magi.client.magi.Notice
import community.catalyst.magi.client.magi.PersonaInfo
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertTrue

class FeedTest {
    private fun persona(id: String, name: String) = PersonaInfo(id = id, name = name, sharing = "never", members = emptyList())

    private fun notice(id: String, createdMs: ULong, urgency: String = "low") = Notice(
        id = id, persona = Feed.ID, message = "m-$id", title = "Title $id", text = "Text $id",
        urgency = urgency, createdMs = createdMs, deliveries = emptyList(),
    )

    @Test
    fun theFeedIsAnEntryAfterThePersonas() {
        val entries = Feed.entries(listOf(persona("persona:magi", "Magi"), persona("persona:engineering", "Engineering")))
        assertEquals(
            listOf("persona:magi" to "Magi", "persona:engineering" to "Engineering", "system:magi" to "Magi system"),
            entries,
        )
    }

    @Test
    fun theFeedIsAnEntryWithNoPersonas() {
        assertEquals(listOf("system:magi" to "Magi system"), Feed.entries(emptyList()))
    }

    @Test
    fun onlyTheFeedIsReadOnly() {
        assertTrue(Feed.readOnly("system:magi"))
        assertFalse(Feed.readOnly("persona:magi"))
        assertFalse(Feed.readOnly("persona:engineering"))
        assertFalse(Feed.readOnly("magi"))
        assertFalse(Feed.readOnly(""))
    }

    @Test
    fun theNewestNoticeIsFirst() {
        val shown = Feed.newestFirst(listOf(notice("a", 1_000UL), notice("c", 3_000UL), notice("b", 2_000UL)))
        assertEquals(listOf("c", "b", "a"), shown.map { it.id })
    }

    @Test
    fun theUrgencyHasAWord() {
        assertEquals("Low", Feed.urgency("low"))
        assertEquals("Normal", Feed.urgency("normal"))
        assertEquals("High", Feed.urgency("high"))
        assertEquals("Page", Feed.urgency("page"))
        assertEquals("later", Feed.urgency("later"))
    }
}
