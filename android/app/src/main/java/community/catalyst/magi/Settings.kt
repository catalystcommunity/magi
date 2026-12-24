package community.catalyst.magi

import android.content.Context
import android.content.SharedPreferences

/**
 * Settings and the session, in the private preferences of the app. With
 * the identity sign-in, the token is a 12-hour user token; refresh gives a
 * new one while the login session is active (7 days). With linkchain, the
 * app keeps the credential and gets each 1-hour token by exchange
 * (Linkchain.kt). now is the clock of the times of the sign-in: a test
 * gives a fake clock.
 */
class Settings(private val p: SharedPreferences, val now: () -> Long = System::currentTimeMillis) {
    constructor(context: Context) : this(context.getSharedPreferences("magi", Context.MODE_PRIVATE))

    var server: String
        get() = p.getString("server", "") ?: ""
        set(v) = p.edit().putString("server", v).apply()
    var identity: String
        get() = p.getString("identity", "") ?: ""
        set(v) = p.edit().putString("identity", v).apply()
    /** The app asked for the notification permission once. */
    var askedNotify: Boolean
        get() = p.getBoolean("asked_notify", false)
        set(v) = p.edit().putBoolean("asked_notify", v).apply()
    /** The app showed how Magi becomes the assistant app of the phone, one time. */
    var askedAssistant: Boolean
        get() = p.getBoolean("asked_assistant", false)
        set(v) = p.edit().putBoolean("asked_assistant", v).apply()
    /**
     * The wake word: the microphone listens for the names of the personas
     * ("Hey, Archimedes") at all times. It listens with the app closed,
     * with the screen locked, and after the phone starts. It is on by
     * default. It is the only choice of the microphone that the app keeps.
     * Off: the microphone runs only for live talk (the microphone button)
     * and for the assistant gesture. Live talk is not a setting: the app
     * does not keep it.
     */
    var wakeWord: Boolean
        get() = p.getBoolean("wake_word", true)
        set(v) = p.edit().putBoolean("wake_word", v).apply()
    var speakReplies: Boolean
        get() = p.getBoolean("speak", true)
        set(v) = p.edit().putBoolean("speak", v).apply()
    /**
     * "Sounds when Magi listens": the "listening" sound after a name and the
     * "heard" sound when a spoken turn goes to Magi (Ack.kt). It is on by
     * default. The closing tone and the notice tone do not depend on it.
     */
    var listenSounds: Boolean
        get() = p.getBoolean("listen_sounds", true)
        set(v) = p.edit().putBoolean("listen_sounds", v).apply()

    /** The app asked for the microphone permission once, for the wake word. */
    var askedMic: Boolean
        get() = p.getBoolean("asked_mic", false)
        set(v) = p.edit().putBoolean("asked_mic", v).apply()

    /**
     * True one time: the wake word is on and the app has no permission for
     * the microphone. The app then asks for it. A refusal stays: the app
     * does not ask again at each start, and the chat status tells why the
     * microphone is off. A touch of the button asks again.
     */
    fun askMicNow(granted: Boolean): Boolean {
        if (granted || !wakeWord || askedMic) return false
        askedMic = true
        return true
    }
    /** The tab that the person used last ("Talk", "Feed", "Tasks", ...), and the persona of the last conversation. */
    var lastTab: String
        get() = p.getString("last_tab", "Talk") ?: "Talk"
        set(v) { if (v != lastTab) p.edit().putString("last_tab", v).apply() }
    var lastPersona: String
        get() = p.getString("last_persona", "persona:magi") ?: "persona:magi"
        // The feed is read-only: talk never goes to it.
        set(v) { if (v != lastPersona && !Feed.readOnly(v)) p.edit().putString("last_persona", v).apply() }

    /** Why the last update of the app did not install; "" after an update that installed. Magi gets it (put-device). */
    var updateError: String
        get() = p.getString("update_error", "") ?: ""
        set(v) = p.edit().putString("update_error", v).apply()
    /** The build that the app downloaded and that waits for the person, and its version name. */
    var readyBuild: Long
        get() = p.getLong("ready_build", 0)
        set(v) = p.edit().putLong("ready_build", v).apply()
    var readyName: String
        get() = p.getString("ready_name", "") ?: ""
        set(v) = p.edit().putString("ready_name", v).apply()
    /** The build of the install that the person started. */
    var updateBuild: Long
        get() = p.getLong("update_build", 0)
        set(v) = p.edit().putLong("update_build", v).apply()

    /** "dark" (the default), "light", or "system". */
    var theme: String
        get() = p.getString("theme", "dark") ?: "dark"
        set(v) = p.edit().putString("theme", v).apply()

    /** The role of the last visit (get-access): the tabs show the admin views. Magi checks each call. */
    var operator: Boolean
        get() = p.getBoolean("operator", false)
        set(v) = p.edit().putBoolean("operator", v).apply()

    val token: String? get() = p.getString("token", null)?.takeIf { now() < tokenExpiresMs }
    val tokenExpiresMs: Long get() = p.getLong("token_expires", 0)
    var subject: String
        get() = p.getString("subject", "") ?: ""
        private set(v) = p.edit().putString("subject", v).apply()

    /** With linkchain: the time to get the next token by exchange. */
    val tokenDueMs: Long get() = p.getLong("token_due", 0)

    /** With linkchain: the token came from an exchange after Magi refused the token before it (a 401). */
    val tokenAfterRefusal: Boolean get() = p.getBoolean("token_after_401", false)

    fun saveToken(token: String, subject: String, expiresMs: Long, dueMs: Long = expiresMs, afterRefusal: Boolean = false) {
        p.edit().putString("token", token).putString("subject", subject).putLong("token_expires", expiresMs).putLong("token_due", dueMs)
            .putBoolean("token_after_401", afterRefusal).apply()
    }

    /** Forgets the sign-in: the token, and the credential of linkchain. */
    fun clearToken() {
        p.edit().remove("token").remove("subject").remove("token_expires").remove("token_due").remove("token_after_401").remove("operator").apply()
        clearCredential()
    }

    /** A token, or a credential that gets one. */
    val signedIn: Boolean get() = token != null || credential != null

    /**
     * The sign-in through linkchain: the credential (keep it secret), the
     * URL of linkchain, and the time of the last renewal of the credential.
     * The time of a renewal is the time of its start: a renewal that fails
     * also waits 10 minutes for the next try.
     */
    val credential: String? get() = p.getString("credential", null)
    val linkchainUrl: String get() = p.getString("linkchain_url", "") ?: ""
    var renewedMs: Long
        get() = p.getLong("credential_renewed", 0)
        set(v) = p.edit().putLong("credential_renewed", v).apply()

    fun saveCredential(credential: String, linkchainUrl: String) {
        p.edit().putString("credential", credential).putString("linkchain_url", linkchainUrl)
            .putLong("credential_renewed", now()).apply()
    }

    /** linkchain refused the credential, maybe with no screen open: the login page says that the sign in ended. */
    var signInEnded: Boolean
        get() = p.getBoolean("signin_ended", false)
        set(v) = p.edit().putBoolean("signin_ended", v).apply()

    fun clearCredential() {
        p.edit().remove("credential").remove("linkchain_url").remove("credential_renewed").apply()
    }

    /** The URL of linkchain for the login that waits to finish; "" for the identity sign-in. */
    var loginLinkchainUrl: String
        get() = p.getString("login_linkchain", "") ?: ""
        set(v) = p.edit().putString("login_linkchain", v).apply()

    /** The login that this app started and waits to finish. Keep login_id secret. */
    var pendingLogin: Pair<String, Long>?
        get() = p.getString("login_id", null)?.let { it to p.getLong("login_expires", 0) }
        set(v) {
            val e = p.edit()
            if (v == null) e.remove("login_id").remove("login_expires") else e.putString("login_id", v.first).putLong("login_expires", v.second)
            e.apply()
        }
}
