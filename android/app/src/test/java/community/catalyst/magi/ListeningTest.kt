package community.catalyst.magi

import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertTrue

class ListeningTest {
    @Test
    fun theWakeWordOrLiveTalkWantsTheMicrophone() {
        assertTrue(Listening.micWanted(wakeWord = true, liveTalk = false))
        assertTrue(Listening.micWanted(wakeWord = false, liveTalk = true))
        assertTrue(Listening.micWanted(wakeWord = true, liveTalk = true))
        // The wake word off and no live talk: no listening in the background.
        assertFalse(Listening.micWanted(wakeWord = false, liveTalk = false))
    }

    @Test
    fun theButtonHasThreeStates() {
        assertEquals(Listening.Button.OFF, Listening.button(micOn = false, conversationOpen = false))
        // Android refused the microphone during a conversation: the button shows off.
        assertEquals(Listening.Button.OFF, Listening.button(micOn = false, conversationOpen = true))
        assertEquals(Listening.Button.NAMES, Listening.button(micOn = true, conversationOpen = false))
        assertEquals(Listening.Button.LIVE, Listening.button(micOn = true, conversationOpen = true))
    }

    @Test
    fun aTapStartsOrEndsLiveTalk() {
        assertEquals(Listening.Tap.START_LIVE, Listening.tap(permitted = true, shown = Listening.Button.OFF))
        // Listening for a name: the tap starts live talk, and the wake word stays on.
        assertEquals(Listening.Tap.START_LIVE, Listening.tap(permitted = true, shown = Listening.Button.NAMES))
        // A second tap, or a tap in a conversation that a name opened, ends it.
        assertEquals(Listening.Tap.END_LIVE, Listening.tap(permitted = true, shown = Listening.Button.LIVE))
        for (shown in Listening.Button.entries) assertEquals(Listening.Tap.ASK_PERMISSION, Listening.tap(permitted = false, shown = shown))
    }

    @Test
    fun aTapAfterAndroidRefusedTheMicrophoneStartsLiveTalkAgain() {
        // The conversation is open, and the microphone is off: the button shows off.
        val shown = Listening.button(micOn = false, conversationOpen = true)
        assertEquals(Listening.Tap.START_LIVE, Listening.tap(permitted = true, shown = shown))
    }

    @Test
    fun theEndOfLiveTalkKeepsTheMicrophoneForTheWakeWord() {
        assertFalse(Listening.stopAfterConversation(micOwned = true, micOn = true, wakeWord = true))
        assertTrue(Listening.stopAfterConversation(micOwned = true, micOn = true, wakeWord = false))
    }

    @Test
    fun theEndOfAConversationOfANameKeepsTheMicrophone() {
        // A name opened the conversation: the microphone was on before it, for the wake word.
        assertFalse(Listening.stopAfterConversation(micOwned = false, micOn = true, wakeWord = false))
        assertFalse(Listening.stopAfterConversation(micOwned = false, micOn = true, wakeWord = true))
    }

    @Test
    fun aMicrophoneThatStoppedByItselfIsNotStoppedAgain() {
        // stop() clears the problem text; the microphone is already off.
        assertFalse(Listening.stopAfterConversation(micOwned = true, micOn = false, wakeWord = false))
    }

    @Test
    fun aStopSendsTheNewStateToMagi() {
        // The person turned the wake word off, or live talk ended: Magi gets the new state.
        assertTrue(Listening.helloAfterStop(micWasOn = true, signInEnds = false))
        // The microphone was off: nothing changed.
        assertFalse(Listening.helloAfterStop(micWasOn = false, signInEnds = false))
    }

    @Test
    fun aSignOutSendsNoHello() {
        // A hello after the sign out has no credential: its 401 ends the sign in a second time.
        assertFalse(Listening.helloAfterStop(micWasOn = true, signInEnds = true))
        assertFalse(Listening.helloAfterStop(micWasOn = false, signInEnds = true))
    }
}
