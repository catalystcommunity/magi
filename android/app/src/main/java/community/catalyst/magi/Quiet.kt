package community.catalyst.magi

import community.catalyst.magi.client.magi.Attention
import community.catalyst.magi.client.magi.AttentionHours
import java.time.Instant
import java.time.ZoneId
import java.time.ZonedDateTime
import java.time.format.DateTimeFormatter

/**
 * The attention settings of the person in the menu: quiet mode, and the
 * night rest. Magi keeps the settings and holds the notices; the phone
 * only sets them.
 */
object Quiet {
    /** The start and the end of the day of the night rest. */
    const val DAY_START = "07:00"
    const val DAY_END = "22:00"

    /** The quiet times of the menu: the label and the minutes. */
    val choices = listOf("1 hour" to 60L, "2 hours" to 120L, "8 hours" to 480L)

    /** The next 07:00 in the zone, in milliseconds. */
    fun morning(nowMs: Long, zone: ZoneId): Long {
        val now = ZonedDateTime.ofInstant(Instant.ofEpochMilli(nowMs), zone)
        var t = now.withHour(7).withMinute(0).withSecond(0).withNano(0)
        if (!t.isAfter(now)) t = t.plusDays(1)
        return t.toInstant().toEpochMilli()
    }

    /** The menu label: quiet mode with its end, or the offer. */
    fun label(a: Attention?, nowMs: Long, zone: ZoneId): String {
        val until = a?.quietUntilMs?.toLong() ?: 0L
        if (until <= nowMs) return "Quiet mode"
        val t = ZonedDateTime.ofInstant(Instant.ofEpochMilli(until), zone)
        val day = if (t.toLocalDate() == ZonedDateTime.ofInstant(Instant.ofEpochMilli(nowMs), zone).toLocalDate()) "" else t.format(DateTimeFormatter.ofPattern("EEE "))
        return "Quiet until $day${t.format(DateTimeFormatter.ofPattern("HH:mm"))}"
    }

    /** The night rest: all notices but a page wait for the day. */
    val night = listOf("low", "normal", "high").map { AttentionHours(urgency = it, start = DAY_START, end = DAY_END) }

    /** True when the person has hours for a notice (the night rest, or hours of their own). */
    fun rests(a: Attention?) = a?.hours?.isNotEmpty() == true
}
