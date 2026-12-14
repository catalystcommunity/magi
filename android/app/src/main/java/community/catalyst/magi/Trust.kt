package community.catalyst.magi

import community.catalyst.magi.client.magi.KnowledgeFact
import community.catalyst.magi.client.magi.KnowledgeItem
import community.catalyst.magi.client.magi.KnowledgeRecord

/**
 * Trust of knowledge records (docs/knowledge.md, "Trust"; owner decision
 * O4). An untrusted record is text of others (a page, mail, another
 * person) that the person did not promote: no prompt shows it. Only the
 * owner promotes it, with the token of the person, one record at a time.
 * The dialog quotes the exact text, because Magi then uses it as true.
 * These functions have no Android imports, for the unit tests.
 */
object Trust {
    const val PROMOTE = "Promote"
    const val LABEL = "untrusted: text of others that you did not promote"

    fun untrusted(trust: String) = trust == "untrusted"

    fun canPromote(i: KnowledgeItem) = i.mine && untrusted(i.trust)
    fun canPromote(f: KnowledgeFact) = f.mine && f.status == "current" && untrusted(f.trust)
    fun canPromote(r: KnowledgeRecord) = r.mine && untrusted(r.trust)

    /** The exact text of a record, as the dialog quotes it. */
    fun text(i: KnowledgeItem) = if (i.summary.isEmpty()) i.label else "${i.label}: ${i.summary}"
    fun text(i: KnowledgeItem, f: KnowledgeFact): String {
        val other = f.other ?: f.value ?: ""
        return if (f.direction == "in") "$other ${f.relation} ${i.label}" else "${i.label} ${f.relation} $other"
    }
    fun text(r: KnowledgeRecord) = if (r.summary.isEmpty()) r.title else "${r.title}: ${r.summary}"

    /** The question of the dialog before a promote. */
    fun question(text: String) = "Promote this record? Magi then uses it as true:\n“$text”"
}
