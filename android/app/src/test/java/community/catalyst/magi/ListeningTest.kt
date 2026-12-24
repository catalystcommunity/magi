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

    @Test
    fun aNamePlaysTheListeningSoundOneTimeForEachSegment() {
        // The spotter found a name in segment 1: no sound for it yet.
        assertTrue(Listening.listeningSound(enabled = true, segment = 1, lastSegment = 0))
        // The same segment again: the sound played already.
        assertFalse(Listening.listeningSound(enabled = true, segment = 1, lastSegment = 1))
        // The next segment has a name: the sound plays again.
        assertTrue(Listening.listeningSound(enabled = true, segment = 2, lastSegment = 1))
    }

    @Test
    fun aTurnThatThePhoneSendsPlaysTheHeardSound() {
        // The person, with a voice print, while a reply plays (the person took the turn).
        val verified = Listening.echo(verified = true, replyPlays = true, lastReplyStopped = false, sinceReplyEndMs = 0, turnMs = 2000)
        assertFalse(verified)
        assertTrue(Listening.heardSound(enabled = true, echo = verified))
        // No voice print, and the last reply ended long before the turn.
        val late = Listening.echo(verified = false, replyPlays = false, lastReplyStopped = false, sinceReplyEndMs = 60_000, turnMs = 2000)
        assertFalse(late)
        assertTrue(Listening.heardSound(enabled = true, echo = late))
    }

    @Test
    fun aTurnThatTheEchoGateDropsPlaysNoSound() {
        // No voice print, and a reply plays: the turn is the loudspeaker.
        val playing = Listening.echo(verified = false, replyPlays = true, lastReplyStopped = false, sinceReplyEndMs = 60_000, turnMs = 2000)
        assertTrue(playing)
        assertFalse(Listening.heardSound(enabled = true, echo = playing))
        // The reply ended less than the turn and 300 ms before: the turn is its end.
        val tail = Listening.echo(verified = false, replyPlays = false, lastReplyStopped = false, sinceReplyEndMs = 2299, turnMs = 2000)
        assertTrue(tail)
        assertFalse(Listening.heardSound(enabled = true, echo = tail))
    }

    @Test
    fun theEchoGateEndsAtTheTurnAnd300Ms() {
        assertTrue(Listening.echo(verified = false, replyPlays = false, lastReplyStopped = false, sinceReplyEndMs = 2299, turnMs = 2000))
        assertFalse(Listening.echo(verified = false, replyPlays = false, lastReplyStopped = false, sinceReplyEndMs = 2300, turnMs = 2000))
        // The person stopped the last reply: the turn after it is the person.
        assertFalse(Listening.echo(verified = false, replyPlays = false, lastReplyStopped = true, sinceReplyEndMs = 0, turnMs = 2000))
    }

    @Test
    fun theSettingOffPlaysNoSound() {
        assertFalse(Listening.listeningSound(enabled = false, segment = 1, lastSegment = 0))
        assertFalse(Listening.heardSound(enabled = false, echo = false))
    }
}
