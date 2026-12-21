package community.catalyst.magi

import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertNull

class HealthTest {
    private val phone = Health.Phone(level = 41, scale = 50, status = 3, alarmVolume = 5, alarmMax = 7, ringerMode = 1, filter = 2,
        dndAccess = false, notify = true)
    private val noPermission = Health.MicState(wanted = true, on = false, problem = "Magi has no permission for the microphone.",
        models = "ok", wakeNames = 3)

    @Test
    fun theReportHasTheStateOfHandsFreeTalk() {
        val c = Ear.Counters()
        c.listenMs.set(61_500)
        c.soundMs.set(4_000)
        c.wakes.set(2)
        c.turns.set(1)
        c.dropped.set(1)
        val h = Health.report(300, phone, c, noPermission)
        assertEquals(true, h.micWanted)
        assertEquals(false, h.micOn)
        assertEquals("Magi has no permission for the microphone.", h.micProblem)
        assertEquals("ok", h.models)
        assertEquals(3UL, h.wakeNames)
        // The fields from before.
        assertEquals(82UL, h.battery)
        assertEquals(false, h.charging)
        assertEquals(300UL, h.windowS)
        assertEquals(61UL, h.listenS)
        assertEquals(4UL, h.soundS)
        assertEquals(2UL, h.wakes)
        assertEquals(1UL, h.turns)
        assertEquals(1UL, h.dropped)
        assertEquals(5UL, h.alarmVolume)
        assertEquals(7UL, h.alarmMax)
        assertEquals("vibrate", h.ringer)
        assertEquals("priority", h.dnd)
        assertEquals(false, h.dndAccess)
        assertEquals(true, h.notify)
        // The report takes the counters.
        assertEquals(0L, c.listenMs.get())
        assertEquals(0L, c.wakes.get())
    }

    @Test
    fun aPhoneThatNeverListenedTellsWhy() {
        // The microphone never started: no counters, and the report still says why.
        val h = Health.report(300, phone, null, noPermission)
        assertNull(h.listenS)
        assertNull(h.wakes)
        assertEquals(true, h.micWanted)
        assertEquals(false, h.micOn)
        assertEquals("Magi has no permission for the microphone.", h.micProblem)
    }

    @Test
    fun theReportOfAListeningPhone() {
        val h = Health.report(0, phone, Ear.Counters(), Health.MicState(wanted = true, on = true, problem = "", models = "failed", wakeNames = 0))
        assertEquals(true, h.micOn)
        assertEquals("", h.micProblem)
        assertEquals("failed", h.models)
        assertEquals(0UL, h.wakeNames)
        assertEquals(0UL, h.listenS)
    }

    @Test
    fun theProblemHasAtMost200Characters() {
        val h = Health.report(0, phone, null, noPermission.copy(problem = "x".repeat(300)))
        assertEquals("x".repeat(Health.MAX_MIC_PROBLEM), h.micProblem)
        assertEquals(200, Health.MAX_MIC_PROBLEM)
    }

    @Test
    fun theModels() {
        assertEquals("absent", Health.models(present = false, failed = false))
        assertEquals("absent", Health.models(present = false, failed = true))
        assertEquals("failed", Health.models(present = true, failed = true))
        assertEquals("ok", Health.models(present = true, failed = false))
    }
}
