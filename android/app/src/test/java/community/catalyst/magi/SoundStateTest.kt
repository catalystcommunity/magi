package community.catalyst.magi

import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertNull

class SoundStateTest {
    @Test
    fun theRingerMapsTheNumbers() {
        assertEquals("silent", SoundState.ringer(0))
        assertEquals("vibrate", SoundState.ringer(1))
        assertEquals("normal", SoundState.ringer(2))
        assertNull(SoundState.ringer(7))
    }

    @Test
    fun theDndMapsTheNumbers() {
        assertEquals("off", SoundState.dnd(1))
        assertEquals("priority", SoundState.dnd(2))
        assertEquals("none", SoundState.dnd(3))
        assertEquals("alarms", SoundState.dnd(4))
        assertNull(SoundState.dnd(0))
    }
}
