package community.catalyst.magi

import community.catalyst.magi.client.magi.HeldCall

/**
 * Held calls: a persona that read text of other people or systems (a
 * page, an event, a Longhouse item) cannot keep knowledge, start work, or
 * send text to others in that turn and the next. Magi holds the call
 * (docs/prompt-injection.md). The person confirms it in the conversation
 * of the persona, and it runs one time, or rejects it. The request goes
 * with the token of the person: a persona cannot confirm. These functions
 * have no Android imports, for the unit tests.
 */
object Held {
    const val CONFIRM = "Confirm"
    const val REJECT = "Reject"

    /** The open calls of one persona, the newest first. */
    fun of(calls: List<HeldCall>, persona: String) =
        calls.filter { it.persona == persona && it.state == "open" }.sortedByDescending { it.createdMs }

    /** The line above a call: who wants it, and why it waits. */
    fun head(c: HeldCall, personaName: String): String {
        val read = if (c.marks.isEmpty()) "" else " (${c.marks.joinToString(", ")})"
        return "$personaName wants to do this. It read text of others before$read, so it waits for you."
    }

    /** The line that names the tool of the call: the summary has it in words only. */
    fun tool(c: HeldCall) = "Tool: ${c.tool}"
}
