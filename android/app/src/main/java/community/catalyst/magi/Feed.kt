package community.catalyst.magi

import community.catalyst.magi.client.magi.Notice
import community.catalyst.magi.client.magi.PersonaInfo

/**
 * The system feed: Magi tells about its own health there
 * (docs/decisions/0025-system-feed.md). It is not a persona: it does not
 * come from ListPersonas, nobody answers in it, and the person does not
 * write or talk in it. These functions have no Android imports, for the
 * unit tests.
 */
object Feed {
    const val ID = "system:magi"
    const val NAME = "Magi system"

    /** The entries of the persona choice (id to name): the personas, then the feed. */
    fun entries(personas: List<PersonaInfo>): List<Pair<String, String>> = personas.map { it.id to it.name } + (ID to NAME)

    /** The feed is read-only: no text, no talk, no wake word, no voice. */
    fun readOnly(id: String) = id == ID

    /** The notices as the feed shows them: the newest first. */
    fun newestFirst(notices: List<Notice>) = notices.sortedByDescending { it.createdMs }

    /** The word for the urgency of a notice. */
    fun urgency(u: String) = when (u) {
        "page" -> "Page"
        "high" -> "High"
        "normal" -> "Normal"
        "low" -> "Low"
        else -> u
    }
}
