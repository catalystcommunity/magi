package community.catalyst.magi

import community.catalyst.magi.client.magi.HeldCall
import kotlin.test.Test
import kotlin.test.assertEquals

class HeldTest {
    private fun held(id: String, persona: String, createdMs: ULong, state: String = "open", marks: List<String> = listOf("read_page")) = HeldCall(
        id = id, persona = persona, stream = "str_1", tool = "remember", args = mapOf("value" to "x"),
        summary = "Taking a note (value: x)", marks = marks, state = state, createdMs = createdMs, expiresMs = createdMs + 86_400_000UL,
    )

    @Test
    fun theConversationShowsTheOpenCallsOfItsPersonaNewestFirst() {
        val calls = listOf(
            held("a", "persona:magi", 1_000UL),
            held("b", "persona:engineering", 2_000UL),
            held("c", "persona:magi", 3_000UL),
            held("d", "persona:magi", 4_000UL, state = "confirmed"),
        )
        assertEquals(listOf("c", "a"), Held.of(calls, "persona:magi").map { it.id })
        assertEquals(listOf("b"), Held.of(calls, "persona:engineering").map { it.id })
        assertEquals(emptyList<String>(), Held.of(calls, "system:magi").map { it.id })
    }

    @Test
    fun theHeadNamesThePersonaAndWhatItRead() {
        assertEquals(
            "Juniper wants to do this. It read text of others before (read_page, calendar context), so it waits for you.",
            Held.head(held("a", "persona:magi", 1UL, marks = listOf("read_page", "calendar context")), "Juniper"),
        )
        assertEquals("Juniper wants to do this. It read text of others before, so it waits for you.", Held.head(held("a", "persona:magi", 1UL, marks = emptyList()), "Juniper"))
    }

    @Test
    fun theToolLineNamesTheTool() {
        assertEquals("Tool: start_task_queue", Held.tool(held("a", "persona:magi", 1UL).copy(tool = "start_task_queue")))
        assertEquals("Tool: remember", Held.tool(held("a", "persona:magi", 1UL)))
    }

    @Test
    fun theButtonsAreConfirmAndReject() {
        assertEquals(listOf("Confirm", "Reject"), listOf(Held.CONFIRM, Held.REJECT))
    }
}
