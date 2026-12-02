package community.catalyst.magi

// SoundState maps Android sound constants to human-readable words.
// These functions take plain Int values and return String? with no Android imports.

object SoundState {
    /** Map the ringer mode to a word.
     *  0 = silent, 1 = vibrate, 2 = normal, other = null. */
    fun ringer(mode: Int): String? {
        return when (mode) {
            0 -> "silent"
            1 -> "vibrate"
            2 -> "normal"
            else -> null
        }
    }

    /** Map the interruption filter to a word.
     *  1 = off, 2 = priority, 3 = none, 4 = alarms, other = null. */
    fun dnd(filter: Int): String? {
        return when (filter) {
            1 -> "off"
            2 -> "priority"
            3 -> "none"
            4 -> "alarms"
            else -> null
        }
    }
}
