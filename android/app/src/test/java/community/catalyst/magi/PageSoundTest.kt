package community.catalyst.magi

import kotlin.math.abs
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertTrue

class PageSoundTest {
    @Test
    fun theAlarmIsLoudAndLoopsWithNoClick() {
        val pcm = PageSound.pcm()
        // Four beeps and a rest: between 1 and 3 seconds for one round.
        assertTrue(pcm.size in PageSound.RATE..3 * PageSound.RATE, "length ${pcm.size}")
        assertTrue(pcm.maxOf { abs(it.toInt()) } > Short.MAX_VALUE * 8 / 10, "the alarm is not loud")
        assertEquals(0, pcm.first().toInt())
        assertEquals(0, pcm.last().toInt())
        // The rest at the end is silent.
        assertTrue(pcm.takeLast(PageSound.RATE / 2).all { it.toInt() == 0 })
        // The beeps have sound in more than a third of the round before the rest.
        val loud = pcm.count { abs(it.toInt()) > Short.MAX_VALUE / 4 }
        assertTrue(loud > pcm.size / 5, "loud samples $loud of ${pcm.size}")
    }

    @Test
    fun theVolumeFloorIsSeventyPercent() {
        assertEquals(5, PageSound.floor(7))
        assertEquals(11, PageSound.floor(15))
        assertEquals(1, PageSound.floor(1))
        assertEquals(0, PageSound.floor(0))
    }
}
