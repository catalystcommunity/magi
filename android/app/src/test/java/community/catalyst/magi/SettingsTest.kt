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
    fun handsFreeIsOnInANewInstall() {
        val s = Settings(Prefs().prefs)
        assertTrue(s.micOn)
        assertFalse(s.micChosen)
    }

    @Test
    fun anExplicitOffStays() {
        val p = Prefs()
        Settings(p.prefs).micOn = false
        // A new start of the app reads the same preferences.
        val s = Settings(p.prefs)
        assertFalse(s.micOn)
        assertTrue(s.micChosen)
        assertEquals(true, p.values["mic_chosen"])
        assertEquals(false, p.values["mic_on"])
        s.micOn = true
        assertTrue(Settings(p.prefs).micOn)
    }

    @Test
    fun theChoiceOfAnOlderBuildStays() {
        // A build before the default wrote mic_on only when the person touched the button.
        val off = Settings(Prefs(hashMapOf("mic_on" to false)).prefs)
        assertFalse(off.micOn)
        assertTrue(off.micChosen)
        assertTrue(Settings(Prefs(hashMapOf("mic_on" to true)).prefs).micOn)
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
    fun noQuestionWithThePermissionOrWithHandsFreeOff() {
        val s = Settings(Prefs().prefs)
        assertFalse(s.askMicNow(granted = true))
        assertFalse(s.askedMic)
        s.micOn = false
        assertFalse(s.askMicNow(granted = false))
        assertFalse(s.askedMic)
        // The person turns hands-free talk on again, with no permission: the one question comes.
        s.micOn = true
        assertTrue(s.askMicNow(granted = false))
    }
}
