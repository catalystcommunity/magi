package community.catalyst.magi

import android.content.SharedPreferences
import java.lang.reflect.InvocationHandler
import java.lang.reflect.Proxy
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertTrue

class SettingsTest {
    /**
     * Preferences in memory. A proxy, not a class: the test then does not
     * depend on the nullability of the platform signatures.
     */
    private class Prefs(val values: HashMap<String, Any?> = HashMap()) {
        private val editor: SharedPreferences.Editor = Proxy.newProxyInstance(javaClass.classLoader, arrayOf(SharedPreferences.Editor::class.java),
            InvocationHandler { proxy, m, args ->
                when (m.name) {
                    "remove" -> { values.remove(args!![0] as String); proxy }
                    "clear" -> { values.clear(); proxy }
                    "commit" -> true
                    "apply" -> null
                    else -> { values[args!![0] as String] = args[1]; proxy }
                }
            }) as SharedPreferences.Editor
        val prefs: SharedPreferences = Proxy.newProxyInstance(javaClass.classLoader, arrayOf(SharedPreferences::class.java),
            InvocationHandler { _, m, args ->
                when (m.name) {
                    "edit" -> editor
                    "contains" -> values.containsKey(args!![0] as String)
                    "getAll" -> values
                    "registerOnSharedPreferenceChangeListener", "unregisterOnSharedPreferenceChangeListener" -> null
                    else -> { val k = args!![0] as String; if (values.containsKey(k)) values[k] else args[1] }
                }
            }) as SharedPreferences
    }

    @Test
    fun theWakeWordIsOnInANewInstall() {
        assertTrue(Settings(Prefs().prefs).wakeWord)
    }

    @Test
    fun anExplicitOffOfTheWakeWordStays() {
        val p = Prefs()
        Settings(p.prefs).wakeWord = false
        // A new start of the app reads the same preferences.
        val s = Settings(p.prefs)
        assertFalse(s.wakeWord)
        assertEquals(false, p.values["wake_word"])
        s.wakeWord = true
        assertTrue(Settings(p.prefs).wakeWord)
    }

    @Test
    fun theOldMicrophoneKeysAreIgnored() {
        // A build before this one wrote mic_on=false at a tap on the button.
        // That tap stopped the wake word everywhere: the app does not read it now.
        val p = Prefs(hashMapOf("mic_on" to false, "mic_chosen" to true))
        val s = Settings(p.prefs)
        assertTrue(s.wakeWord)
        assertTrue(s.askMicNow(granted = false))
        s.wakeWord = false
        assertEquals(setOf("mic_on", "mic_chosen", "wake_word", "asked_mic"), p.values.keys)
    }

    @Test
    fun theAppAsksForTheMicrophoneOnce() {
        val p = Prefs()
        val s = Settings(p.prefs)
        assertTrue(s.askMicNow(granted = false))
        assertTrue(s.askedMic)
        // The person refused: no question at the next start.
        assertFalse(s.askMicNow(granted = false))
        assertFalse(Settings(p.prefs).askMicNow(granted = false))
    }

    @Test
    fun noQuestionWithThePermissionOrWithTheWakeWordOff() {
        val s = Settings(Prefs().prefs)
        assertFalse(s.askMicNow(granted = true))
        assertFalse(s.askedMic)
        s.wakeWord = false
        assertFalse(s.askMicNow(granted = false))
        assertFalse(s.askedMic)
        // The person turns the wake word on again, with no permission: the one question comes.
        s.wakeWord = true
        assertTrue(s.askMicNow(granted = false))
    }

    @Test
    fun theListeningSoundsAreOnInANewInstall() {
        assertTrue(Settings(Prefs().prefs).listenSounds)
    }

    @Test
    fun anOffOfTheListeningSoundsStays() {
        val p = Prefs()
        Settings(p.prefs).listenSounds = false
        assertFalse(Settings(p.prefs).listenSounds)
        assertEquals(false, p.values["listen_sounds"])
        Settings(p.prefs).listenSounds = true
        assertTrue(Settings(p.prefs).listenSounds)
    }
}
