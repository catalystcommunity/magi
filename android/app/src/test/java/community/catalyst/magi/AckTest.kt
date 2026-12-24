package community.catalyst.magi

import kotlin.math.abs
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertTrue

class AckTest {
    private fun peak(pcm: ShortArray, fromMs: Int, toMs: Int): Int =
        (Ack.RATE * fromMs / 1000 until Ack.RATE * toMs / 1000).maxOf { abs(pcm[it].toInt()) }

    @Test
    fun theSoundsAreShort() {
        assertEquals(100, Ack.SOUND_MS)
        assertEquals(Ack.RATE * 100 / 1000, Ack.heardPcm.size)
        assertEquals(Ack.RATE * 90 / 1000, Ack.listeningPcm.size)
    }

    @Test
    fun theSoundsAreQuiet() {
        // At most 20 % of the full scale.
        for (pcm in listOf(Ack.heardPcm, Ack.listeningPcm)) {
            val p = peak(pcm, 0, pcm.size * 1000 / Ack.RATE)
            assertTrue(p > 0)
            assertTrue(p <= Short.MAX_VALUE * 0.2, "peak $p")
        }
    }

    @Test
    fun theListeningSoundIsTwoNotes() {
        val pcm = Ack.listeningPcm
        assertTrue(peak(pcm, 0, 40) > 1000)
        // The gap between the notes is silence.
        assertEquals(0, peak(pcm, 40, 50))
        assertTrue(peak(pcm, 50, 90) > 1000)
        // The heard sound is one glide: no gap at that time.
        assertTrue(peak(Ack.heardPcm, 40, 50) > 0)
    }
}
