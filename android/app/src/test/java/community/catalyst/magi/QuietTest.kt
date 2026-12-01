package community.catalyst.magi

import community.catalyst.magi.client.magi.Attention
import java.time.ZoneId
import java.time.ZonedDateTime
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertTrue

class QuietTest {
    private val zone = ZoneId.of("America/Denver")
    private fun at(day: Int, hour: Int, minute: Int = 0) = ZonedDateTime.of(2026, 12, day, hour, minute, 0, 0, zone).toInstant().toEpochMilli()

    @Test
    fun morningIsTheNextSevenOClock() {
        assertEquals(at(2, 7), Quiet.morning(at(1, 23, 30), zone))
        assertEquals(at(1, 7), Quiet.morning(at(1, 3), zone))
        assertEquals(at(2, 7), Quiet.morning(at(1, 7), zone))
    }

    @Test
    fun labelShowsTheEndOfQuietMode() {
        val now = at(1, 21)
        assertEquals("Quiet mode", Quiet.label(null, now, zone))
        assertEquals("Quiet mode", Quiet.label(Attention(quietUntilMs = at(1, 20).toULong(), zone = "UTC", hours = emptyList(), updatedMs = 0u), now, zone))
        assertEquals("Quiet until 23:00", Quiet.label(Attention(quietUntilMs = at(1, 23).toULong(), zone = "UTC", hours = emptyList(), updatedMs = 0u), now, zone))
        assertEquals("Quiet until Wed 07:00", Quiet.label(Attention(quietUntilMs = at(2, 7).toULong(), zone = "UTC", hours = emptyList(), updatedMs = 0u), now, zone))
    }

    @Test
    fun nightRestHoldsAllButAPage() {
        assertEquals(listOf("low", "normal", "high"), Quiet.night.map { it.urgency })
        assertFalse(Quiet.rests(null))
        assertTrue(Quiet.rests(Attention(zone = "UTC", hours = Quiet.night, updatedMs = 0u)))
    }
}
