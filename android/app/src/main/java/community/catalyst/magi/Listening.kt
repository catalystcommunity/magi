package community.catalyst.magi

/**
 * The rules of the microphone (docs/speech-interaction.md, 4.4), with no
 * Android types, so that the unit tests can call them. Talk and the
 * screen use them.
 */
internal object Listening {
    /**
     * The microphone must run: the wake word is on (the menu), or live talk
     * is on (the button). The wake word is the only choice that the app
     * keeps. Live talk ends with its conversation and with the app.
     */
    fun micWanted(wakeWord: Boolean, liveTalk: Boolean): Boolean = wakeWord || liveTalk

    /** The three states of the microphone button. */
    enum class Button { OFF, NAMES, LIVE }

    /**
     * OFF: the microphone is off. NAMES: the microphone listens only for
     * the names of the personas. LIVE: a conversation is open, and speech
     * with no name goes to Magi.
     */
    fun button(micOn: Boolean, conversationOpen: Boolean): Button = when {
        !micOn -> Button.OFF
        conversationOpen -> Button.LIVE
        else -> Button.NAMES
    }

    /** What a tap on the microphone button does. */
    enum class Tap { ASK_PERMISSION, START_LIVE, END_LIVE }

    /**
     * Without the permission, the tap asks for it. The tap does what the
     * button shows: in LIVE (live talk, a name, or the assistant gesture
     * opened the conversation), it ends the conversation. In OFF and in
     * NAMES, it starts live talk. It never turns the wake word off.
     */
    fun tap(permitted: Boolean, shown: Button): Tap = when {
        !permitted -> Tap.ASK_PERMISSION
        shown == Button.LIVE -> Tap.END_LIVE
        else -> Tap.START_LIVE
    }

    /**
     * The end of a conversation of live talk or of the assistant gesture
     * stops the microphone when the wake word does not keep it. micOwned:
     * live talk or the gesture turned the microphone on.
     */
    fun stopAfterConversation(micOwned: Boolean, micOn: Boolean, wakeWord: Boolean): Boolean =
        micOwned && micOn && !micWanted(wakeWord, liveTalk = false)

    /**
     * A stop of the microphone sends the new state to Magi (the hello),
     * except when the sign in ends: then the hello has no credential or a
     * dead one, its 401 ends the sign in a second time, and the phone
     * calls Magi after the sign out.
     */
    fun helloAfterStop(micWasOn: Boolean, signInEnds: Boolean): Boolean = micWasOn && !signInEnds
}
