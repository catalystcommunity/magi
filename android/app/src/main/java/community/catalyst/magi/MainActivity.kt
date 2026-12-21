package community.catalyst.magi

import android.Manifest
import android.app.Activity
import android.app.AlertDialog
import android.content.Intent
import android.content.pm.PackageManager
import android.graphics.Typeface
import android.net.Uri
import android.os.Bundle
import android.view.ViewGroup.LayoutParams
import android.view.WindowInsets
import android.os.Build
import android.widget.FrameLayout
import android.text.InputType
import android.view.Gravity
import android.view.View
import android.view.ViewGroup.LayoutParams.MATCH_PARENT
import android.view.ViewGroup.LayoutParams.WRAP_CONTENT
import android.widget.Button
import android.widget.CheckBox
import android.widget.EditText
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.TextView
import android.widget.Toast
import android.content.ClipData
import android.content.ClipboardManager
import android.content.res.ColorStateList
import android.text.Editable
import android.text.TextWatcher
import android.widget.HorizontalScrollView
import android.widget.ImageView
import android.widget.PopupMenu
import android.widget.ProgressBar
import community.catalyst.magi.Ui.Kind
import community.catalyst.magi.client.identity.BeginLoginRequest
import community.catalyst.magi.client.identity.PollLoginRequest
import community.catalyst.magi.client.identity.RefreshRequest
import community.catalyst.magi.client.magi.ActivityRequest
import community.catalyst.magi.client.magi.CancelTaskRequest
import community.catalyst.magi.client.magi.ConfirmHeldCallRequest
import community.catalyst.magi.client.magi.DecideEgressReviewRequest
import community.catalyst.magi.client.magi.DecideRequest
import community.catalyst.magi.client.magi.EgressReview
import community.catalyst.magi.client.magi.GetAccessRequest
import community.catalyst.magi.client.magi.GetAttentionRequest
import community.catalyst.magi.client.magi.GetAudioRequest
import community.catalyst.magi.client.magi.GetTaskDiffRequest
import community.catalyst.magi.client.magi.HeldCall
import community.catalyst.magi.client.magi.PutAttentionRequest
import community.catalyst.magi.client.magi.AnswerReviewRequest
import community.catalyst.magi.client.magi.ListEgressReviewsRequest
import community.catalyst.magi.client.magi.ListHeldCallsRequest
import community.catalyst.magi.client.magi.ListLinksRequest
import community.catalyst.magi.client.magi.ListNoticesRequest
import community.catalyst.magi.client.magi.ListPersonasRequest
import community.catalyst.magi.client.magi.ListReviewsRequest
import community.catalyst.magi.client.magi.ListTasksRequest
import community.catalyst.magi.client.magi.ListenRequest
import community.catalyst.magi.client.magi.ReportDeliveryRequest
import community.catalyst.magi.client.magi.StopSpeechRequest
import community.catalyst.magi.client.magi.Message
import community.catalyst.magi.client.magi.MessageLink
import community.catalyst.magi.client.magi.PersonaInfo
import community.catalyst.magi.client.magi.ReadRequest
import community.catalyst.magi.client.magi.RejectHeldCallRequest
import community.catalyst.magi.client.magi.ReviewItem
import community.catalyst.magi.client.magi.SayRequest
import community.catalyst.magi.client.magi.SetVisibilityRequest
import community.catalyst.magi.client.magi.TraceRequest
import community.catalyst.magi.client.magi.UnlinkRequest
import community.catalyst.magi.client.magi.CheckOverlapRequest
import community.catalyst.magi.client.magi.Notice
import community.catalyst.magi.client.magi.SpeechPart
import android.media.AudioManager
import android.media.ToneGenerator
import android.os.Handler
import android.os.Looper
import java.text.DateFormat
import java.util.Date
import java.util.concurrent.Executors

/**
 * The Magi Android client. It uses only public APIs: IdentityService or
 * linkchain to sign in, MagiService for the conversation, voice, reviews,
 * and tasks.
 *
 * There are no chats: the person has one stream with each persona. The
 * librarian links messages to earlier ones; the view shows those links as
 * "about" lines. A long press on a message shows its links and who can
 * read it, for correction.
 *
 * Sign in: before a sign-in, the app reads the sign-in of the server from
 * its page (Linkchain.serverSignIn). With "identity", the app asks for the
 * server and the LinkKeys identity, and it starts the login at
 * IdentityService. With "linkchain", the app asks only for the server, and
 * it starts the login at linkchain. linkchain asks for the identity on its
 * own page, or it goes straight to LinkKeys with the identity that it
 * remembers in the browser. "Sign in as someone else" makes linkchain ask
 * again (choose_identity). The browser goes to LinkKeys and then back to
 * this app with RETURN_URL and a one-time code. The app polls with its
 * login_id and the code. The code is useless without the login_id, so an
 * app that claims the same scheme cannot use it.
 *
 * With linkchain, the poll gives a credential. The app does not seal it to
 * a one-time key (credential_key) now: it comes over TLS. The app keeps it in
 * Settings and exchanges it at linkchain for each token of Magi (1 hour).
 * Each carrier of Magi gets its token from Linkchain.token, also the
 * background parts. A refusal of linkchain signs out. Sign out ends the
 * session at linkchain.
 */
class MainActivity : Activity() {
    companion object {
        const val RETURN_URL = "community.catalyst.magi:/signed-in"
        const val MIC_REQUEST = 1
        const val NOTIFY_REQUEST = 2
        /** The one request after sign-in: the microphone for hands-free talk (on by default), and the notifications. */
        const val LISTEN_REQUEST = 3
        /** Why the app asks for the microphone, before Android asks. */
        const val MIC_WHY = "Magi listens for the names of the personas (\u201cHey, Archimedes\u201d). Nothing leaves the phone before a name."
        /** The notices that the conversation shows before the person opens the list. */
        const val NOTICES_SHOWN = 2
        const val WORKING_MS = 3 * 60 * 1000L
    }

    internal lateinit var settings: Settings
    private val main = Handler(Looper.getMainLooper())
    private var micButton: ImageView? = null
    internal lateinit var ui: Ui
    /** The tabs at the bottom. The keyboard hides them. */
    private var navBar: View? = null
    private var barTitle: TextView? = null
    private var barAvatar: TextView? = null
    /** The author and the time of the newest bubble, for the groups and the day lines. */
    private var lastAuthor: String? = null
    private var lastShownMs = 0L
    private var lastId: String? = null
    /** Where the back button goes. Without it, the back button leaves the app. */
    internal var back: (() -> Unit)? = null
        set(v) {
            field = v
            // Since Android 13 the platform asks a callback, and an app for
            // Android 16 does not get onBackPressed.
            if (Build.VERSION.SDK_INT >= 33) {
                val callback = backCallback as android.window.OnBackInvokedCallback
                onBackInvokedDispatcher.unregisterOnBackInvokedCallback(callback)
                if (v != null) onBackInvokedDispatcher.registerOnBackInvokedCallback(android.window.OnBackInvokedDispatcher.PRIORITY_DEFAULT, callback)
            }
        }
    private val backCallback: Any? =
        if (Build.VERSION.SDK_INT >= 33) android.window.OnBackInvokedCallback { back?.let { readGen++; it() } } else null
    private var noticeBar: LinearLayout? = null
    /** The held calls of the persona on the screen, above the conversation. */
    private var heldBar: LinearLayout? = null
    private val work = Executors.newCachedThreadPool()

    internal var persona = "persona:magi"
    private var personas: List<PersonaInfo> = emptyList()
    private val shown = HashMap<String, View>()
    @Volatile private var lastSeq = 0UL
    @Volatile private var readGen = 0
    private lateinit var messages: LinearLayout
    /** Shows that Magi builds a reply to the newest message of a person. */
    private var workingRow: View? = null
    private var workingText: TextView? = null
    /** When the activity of Magi last said that it works on a reply. */
    private var activitySeen = 0L
    private val pollActivity = Runnable { readActivity() }
    private var waitingSince = 0L
    private val hideWorking = Runnable { updateWorking() }
    private lateinit var scroll: ScrollView

    override fun onCreate(state: Bundle?) {
        settings = Settings(this)
        // The theme comes before the first view. Dark is the default.
        val dark = Palette.dark(settings.theme, this)
        setTheme(if (dark) R.style.Magi else R.style.Magi_Light)
        super.onCreate(state)
        ui = Ui(this, Palette(dark))
        Talk.init(this)
        persona = settings.lastPersona
        runCatching { Updater.schedule(this) }.onFailure { android.util.Log.w("MagiUpdater", "schedule: $it") }
        runCatching { Updater.settled(this) }
        if (!handleReturn(intent)) start()
        openNotice(intent)
        openUpdate(intent)
        // A start again of the activity (a new theme) is no new gesture.
        if (state == null) openAssist(intent)
    }

    override fun onResume() {
        super.onResume()
        Updater.foreground = this
        Updater.onReady = { runOnUiThread { showUpdateReady() } }
        Talk.view = talkView
        work.execute {
            runCatching { Updater.check(applicationContext) }
            runOnUiThread { showUpdateReady() }
        }
        if (settings.signedIn) {
            // Hands-free talk, on unless the person turned it off. The start
            // is here, with the activity on the screen: only then Android
            // gives the notice service the microphone type
            // (Attention.start(mic = true)), so the microphone also works
            // later with the screen off.
            Talk.resume("the app is on the screen")
            background(null) { Attention.hello(this, client()) }
            background(null) { val a = client().magi.getAttention(GetAttentionRequest()); runOnUiThread { attention = a } }
        }
    }

    override fun onPause() {
        if (Updater.foreground === this) {
            Updater.foreground = null
            Updater.onReady = null
        }
        // Talk goes on with no screen: the name of a persona still opens a conversation.
        if (Talk.view === talkView) Talk.view = null
        if (settings.signedIn) background(null) { Attention.hello(this, client()) }
        super.onPause()
    }

    @Deprecated("The platform has a newer callback; this one works on each version that the app supports.")
    override fun onBackPressed() {
        val b = back
        if (b == null) {
            @Suppress("DEPRECATION")
            super.onBackPressed()
        } else {
            readGen++
            b()
        }
    }

    override fun onRequestPermissionsResult(code: Int, permissions: Array<out String>, results: IntArray) {
        super.onRequestPermissionsResult(code, permissions, results)
        // The person permitted the microphone: turn it on now.
        if (code == MIC_REQUEST && results.firstOrNull() == PackageManager.PERMISSION_GRANTED) toggleMic()
        if (code == LISTEN_REQUEST) {
            val i = permissions.indexOf(Manifest.permission.RECORD_AUDIO)
            if (i >= 0 && results.getOrNull(i) == PackageManager.PERMISSION_GRANTED) {
                // onResume comes next and starts hands-free talk, with the activity on the screen.
                android.util.Log.i("MagiTalk", "the person permitted the microphone")
            } else if (i >= 0) {
                // The app does not ask again at each start. The chat status tells why the microphone is off.
                android.util.Log.w("MagiTalk", "the person refused the microphone")
                talkView.talkChanged()
            }
        }
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        if (!handleReturn(intent)) openNotice(intent)
        openUpdate(intent)
        openAssist(intent)
    }

    override fun onDestroy() {
        readGen++
        if (Talk.view === talkView) Talk.view = null
        work.shutdownNow()
        super.onDestroy()
    }

    internal fun client(): HttpCarrier = Talk.client()

    /** Runs block on a worker thread and shows a failure in status. */
    internal fun background(status: TextView?, block: () -> Unit) {
        work.execute {
            try {
                block()
            } catch (e: Exception) {
                if (e is RpcException && e.code == 401) runOnUiThread { signOut("Your sign in ended. Sign in again.") }
                else runOnUiThread { status?.text = e.message ?: e.toString() }
            }
        }
    }

    private fun start() {
        val left = settings.tokenExpiresMs - System.currentTimeMillis()
        when {
            !settings.signedIn -> {
                showLogin(if (settings.signInEnded) "Your sign in ended. Sign in again." else "")
                settings.signInEnded = false
            }
            // The first call gets a token by exchange (Linkchain.token).
            settings.credential != null -> showLast()
            left < 2 * 3600_000 -> {
                showLogin("Refreshing the sign in...")
                background(null) {
                    try {
                        val t = client().identity.refresh(RefreshRequest())
                        settings.saveToken(t.token, t.subject, t.expiresMs.toLong())
                        runOnUiThread { showLast() }
                    } catch (e: Exception) {
                        runOnUiThread { signOut("Sign in again.") }
                    }
                }
            }
            else -> showLast()
        }
    }

    /** The tab that the person used last. The conversation is the one of the last persona. */
    private fun showLast() {
        when (settings.lastTab.takeIf { settings.operator || (it != "Network" && it != "Admin") }) {
            "Review" -> showReviews()
            "Network" -> showNetwork()
            "Tasks" -> showTasks()
            "Admin" -> showAdmin()
            "Feed" -> showFeed()
            else -> showConversation()
        }
    }

    // --- Sign in ------------------------------------------------------------

    /**
     * Shows or hides the identity field of the login page: linkchain does
     * not need it. Without the field, the page has "Sign in as someone else".
     */
    private var showIdentity: (Boolean) -> Unit = {}

    private fun showLogin(message: String) {
        navBar = null
        back = null
        val server = ui.field("magi.example.com", settings.server, InputType.TYPE_TEXT_VARIATION_URI)
        val identity = ui.field("name@example.com", settings.identity, InputType.TYPE_TEXT_VARIATION_EMAIL_ADDRESS)
        val identityLabel = label("Your LinkKeys identity")
        val status = ui.text(message, 14f, ui.p.muted).apply { setPadding(0, ui.dp(14), 0, ui.dp(14)) }
        // chooseIdentity: only with linkchain, which then asks for the
        // identity again instead of the one that it remembers.
        fun begin(chooseIdentity: Boolean) {
            var s = server.text.toString().trim().trimEnd('/')
            if (s.isNotEmpty() && !s.contains("://")) s = "https://$s"
            val id = identity.text.toString().trim()
            val problem = when {
                s.isEmpty() -> "Enter the Magi server, for example magi.example.com."
                !s.startsWith("https://") -> "The server must use https."
                else -> null
            }
            if (problem != null) {
                status.text = problem
                status.setTextColor(ui.p.danger)
                return
            }
            status.setTextColor(ui.p.muted)
            server.setText(s)
            settings.server = s
            status.text = "Opening the browser..."
            background(status) {
                val signIn = Linkchain.serverSignIn(s)
                runOnUiThread { showIdentity(signIn.kind != "linkchain") }
                if (signIn.kind == "linkchain") {
                    val b = Linkchain.beginLogin(signIn.linkchainUrl, chooseIdentity)
                    settings.loginLinkchainUrl = signIn.linkchainUrl
                    settings.pendingLogin = b.loginId to b.expiresMs.toLong()
                    runOnUiThread { startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(b.url))) }
                    return@background
                }
                if (!id.contains("@")) {
                    runOnUiThread {
                        status.text = "Enter your identity like name@example.com."
                        status.setTextColor(ui.p.danger)
                    }
                    return@background
                }
                settings.identity = id
                val b = client().identity.beginLogin(BeginLoginRequest(identity = id, client = "android", returnUrl = RETURN_URL))
                settings.loginLinkchainUrl = ""
                settings.pendingLogin = b.loginId to b.expiresMs.toLong()
                runOnUiThread { startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(b.url))) }
            }
        }
        val go = ui.button("Sign in", Kind.PRIMARY) { begin(false) }
        val someoneElse = ui.button("Sign in as someone else", Kind.LINK) { begin(true) }.apply { visibility = View.GONE }
        showIdentity = { on ->
            listOf(identityLabel, identity).forEach { it.visibility = if (on) View.VISIBLE else View.GONE }
            someoneElse.visibility = if (on) View.GONE else View.VISIBLE
        }
        val logo = ImageView(this).apply {
            setImageResource(R.mipmap.ic_launcher_monochrome)
            imageTintList = ColorStateList.valueOf(ui.p.text)
        }
        // The status is above the button, so the keyboard does not hide it.
        val col = ui.column(24).apply {
            gravity = Gravity.CENTER_VERTICAL
            addView(logo, LinearLayout.LayoutParams(ui.dp(150), ui.dp(150)).apply { gravity = Gravity.CENTER_HORIZONTAL })
            addView(ui.text("Magi", 28f, bold = true).apply { gravity = Gravity.CENTER; setPadding(0, 0, 0, ui.dp(20)) })
            addView(label("Magi server"))
            addView(server)
            addView(identityLabel)
            addView(identity)
            addView(status)
            addView(go)
            addView(someoneElse)
        }
        show(ScrollView(this).apply { isFillViewport = true; addView(col, LayoutParams(MATCH_PARENT, MATCH_PARENT)) })
        // With linkchain, linkchain asks for the identity on its own page.
        if (settings.server.isNotEmpty()) {
            val known = settings.server
            work.execute { runCatching { Linkchain.serverSignIn(known) }.onSuccess { runOnUiThread { showIdentity(it.kind != "linkchain") } } }
        }
    }

    /** Finishes a sign in when the browser comes back with the code. */
    private fun handleReturn(intent: Intent?): Boolean {
        val data = intent?.data ?: return false
        if (data.scheme != "community.catalyst.magi") return false
        val code = data.getQueryParameter("code")
        val pending = settings.pendingLogin
        val linkchainUrl = settings.loginLinkchainUrl
        showLogin("Finishing the sign in...")
        if (pending == null || pending.second < System.currentTimeMillis()) {
            showLogin("This sign in is not from this app or it expired. Sign in again.")
            return true
        }
        work.execute {
            try {
                if (linkchainUrl.isNotEmpty()) {
                    Linkchain.finishLogin(settings, linkchainUrl, pending.first, code)
                } else {
                    val r = client().identity.pollLogin(PollLoginRequest(loginId = pending.first, waitMs = 25_000UL, code = code))
                    val token = r.token
                    if (r.status != "complete" || token == null) throw RpcException(0, r.message ?: "The sign in is ${r.status}.")
                    // A credential of an earlier linkchain sign-in must not replace this token.
                    settings.clearCredential()
                    settings.saveToken(token, r.subject ?: "", r.expiresMs?.toLong() ?: 0)
                }
                runOnUiThread { showConversation() }
            } catch (e: Exception) {
                runOnUiThread { showLogin("The sign in failed: ${e.message}") }
            } finally {
                settings.pendingLogin = null
            }
        }
        return true
    }

    private fun signOut(message: String) {
        readGen++
        // The microphone stops; the choice of the person stays for the next sign in.
        Talk.stop(remember = false)
        // With linkchain, the session ends there too: the credential then
        // works nowhere. When linkchain cannot be reached, the session ends
        // at its idle time.
        val credential = settings.credential
        if (credential != null) {
            val url = settings.linkchainUrl
            work.execute { runCatching { Linkchain.endSession(url, credential) } }
        }
        settings.clearToken()
        settings.signInEnded = false
        showLogin(message)
    }

    // --- Conversation -------------------------------------------------------

    /** The tabs at the bottom of each page. */
    private fun nav(current: String): LinearLayout {
        val bar = ui.row().apply { setBackgroundColor(ui.p.surface); setPadding(0, ui.dp(6), 0, ui.dp(6)) }
        val tabs = listOf<Triple<String, Int, () -> Unit>>(
            Triple("Talk", R.drawable.ic_chat, { showConversation() }),
            Triple("Review", R.drawable.ic_review, { showReviews() }),
            Triple("Network", R.drawable.ic_network, { showNetwork() }),
            Triple("Tasks", R.drawable.ic_tasks, { showTasks() }),
            Triple("Admin", R.drawable.ic_admin, { showAdmin() }),
        // Only an operator sees the network reviews and the admin views.
        ).filter { settings.operator || (it.first != "Network" && it.first != "Admin") }
        for ((name, icon, action) in tabs) {
            val color = if (name == current) ui.p.accent else ui.p.muted
            val item = ui.column().apply {
                gravity = Gravity.CENTER
                addView(ImageView(this@MainActivity).apply { setImageResource(icon); imageTintList = ColorStateList.valueOf(color) },
                    LinearLayout.LayoutParams(ui.dp(24), ui.dp(24)))
                addView(ui.text(name, 11f, color, bold = name == current).apply { gravity = Gravity.CENTER })
                isClickable = true
                setOnClickListener { if (name != current) { readGen++; action() } }
            }
            bar.addView(item, LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f))
        }
        navBar = bar
        return bar
    }

    /** The bar at the top of a page: the title and the menu. */
    private fun topBar(title: String, avatar: Boolean = false): LinearLayout {
        val bar = ui.row().apply { setPadding(ui.dp(16), ui.dp(8), ui.dp(4), ui.dp(8)) }
        barAvatar = null
        if (avatar) {
            bar.addView(ui.avatar(title).also { barAvatar = it })
            bar.addView(ui.gap(10))
        }
        bar.addView(ui.text(title, 20f, bold = true).also { barTitle = it }, LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f))
        lateinit var more: ImageView
        more = ui.icon(R.drawable.ic_more, "Menu") { menu(more) }
        bar.addView(more)
        return bar
    }

    /** The settings of the app and the sign out. */
    private fun menu(anchor: View) {
        val m = PopupMenu(this, anchor)
        m.menu.add("Speak replies").apply { isCheckable = true; isChecked = settings.speakReplies }
            .setOnMenuItemClickListener { settings.speakReplies = !settings.speakReplies; true }
        m.menu.add("Wake word (“Hey, ${personaName(persona)}, …”)").apply { isCheckable = true; isChecked = settings.wakeWord }
            .setOnMenuItemClickListener {
                settings.wakeWord = !settings.wakeWord
                // On: listen now. Off: the microphone stops, so that the app does not take all talk in the room.
                if (settings.wakeWord != Talk.on) toggleMic() else talkView.talkChanged()
                true
            }
        m.menu.add(if (Talk.prints.enrolled) "Your voice (Magi knows it)" else "Your voice (teach Magi)").setOnMenuItemClickListener { showVoiceSetup(); true }
        m.menu.add(if (AssistantService.active(this)) "Assistant app: Magi" else "Make Magi the assistant app").setOnMenuItemClickListener { showAssistant(); true }
        // A page sounds as an alarm. With the do-not-disturb access of the
        // phone it sounds also in "total silence".
        m.menu.add(if (Attention.pagesPassDnd(this)) "Pages pass Do Not Disturb" else "Let pages pass Do Not Disturb")
            .setOnMenuItemClickListener { Attention.askDndAccess(this); true }
        // Quiet mode holds all notices, also a page. The night rest holds
        // all but a page until the morning. Magi keeps both settings.
        val now = System.currentTimeMillis()
        val zone = java.time.ZoneId.systemDefault()
        val quiet = m.menu.addSubMenu(Quiet.label(attention, now, zone))
        for ((label, minutes) in Quiet.choices) {
            quiet.add(label).setOnMenuItemClickListener { setAttention(PutAttentionRequest(quietUntilMs = (System.currentTimeMillis() + minutes * 60_000).toULong()), "Quiet for $label. No notice comes, also no page."); true }
        }
        quiet.add("Until 07:00").setOnMenuItemClickListener { setAttention(PutAttentionRequest(quietUntilMs = Quiet.morning(System.currentTimeMillis(), zone).toULong()), "Quiet until 07:00. No notice comes, also no page."); true }
        quiet.add("Off").setOnMenuItemClickListener { setAttention(PutAttentionRequest(quietUntilMs = 0u), "Quiet mode is off."); true }
        m.menu.add("Night rest: only a page from ${Quiet.DAY_END} to ${Quiet.DAY_START}").apply { isCheckable = true; isChecked = Quiet.rests(attention) }
            .setOnMenuItemClickListener {
                if (Quiet.rests(attention)) setAttention(PutAttentionRequest(hours = emptyList()), "Notices come at all hours.")
                else setAttention(PutAttentionRequest(zone = zone.id, hours = Quiet.night), "From ${Quiet.DAY_END} to ${Quiet.DAY_START} only a page comes. The other notices wait for the morning.")
                true
            }
        val theme = m.menu.addSubMenu("Theme")
        for ((label, value) in listOf("Dark" to "dark", "Light" to "light", "As the phone" to "system")) {
            theme.add(label).apply { isCheckable = true; isChecked = settings.theme == value }
                .setOnMenuItemClickListener { settings.theme = value; recreate(); true }
        }
        // The voice of a persona is for all people of the household: an operator sets it.
        if (settings.operator && barAvatar != null) m.menu.add("Voice of ${personaName(persona)}").setOnMenuItemClickListener { showVoices(); true }
        m.menu.add("Check for updates").setOnMenuItemClickListener { checkForUpdates(); true }
        m.menu.add("About").setOnMenuItemClickListener { about(); true }
        m.menu.add("Sign out").setOnMenuItemClickListener { signOut(""); true }
        m.show()
    }

    /** The attention settings of the person as Magi has them; null before the first answer. */
    private var attention: community.catalyst.magi.client.magi.Attention? = null

    /** Changes the attention settings on Magi and tells the person the result. */
    private fun setAttention(req: PutAttentionRequest, done: String) {
        work.execute {
            val result = runCatching { client().magi.putAttention(req) }
            runOnUiThread {
                result.onSuccess { attention = it }
                Toast.makeText(this, result.fold({ done }, { e -> "The change failed: ${e.message ?: e}" }), Toast.LENGTH_LONG).show()
            }
        }
    }

    /** Asks Magi for a newer build now. A build that is ready gives the question to install it. */
    private fun checkForUpdates() {
        Toast.makeText(this, "Checking for updates...", Toast.LENGTH_SHORT).show()
        work.execute {
            val result = runCatching { Updater.check(applicationContext) }
            runOnUiThread {
                val text = result.fold({ r ->
                    when (r) {
                        "ready" -> { askInstall(); showUpdateReady(); null }
                        "up to date" -> "This is the newest build."
                        "no release" -> "The server has no app build."
                        "not signed in" -> "Sign in to check for updates."
                        else -> r
                    }
                }, { e -> "The check failed: ${e.message ?: e}" })
                if (text != null) Toast.makeText(this, text, Toast.LENGTH_LONG).show()
            }
        }
    }

    /** Opened from the notification of a ready update: ask the person. */
    private fun openUpdate(intent: Intent?) {
        if (intent?.getBooleanExtra(Updater.EXTRA_INSTALL, false) != true) return
        intent.removeExtra(Updater.EXTRA_INSTALL)
        askInstall()
    }

    /**
     * Asks the person to install the downloaded build. The app installs
     * nothing without this answer: the phone can show a question or a
     * warning at an install, and the person must expect it.
     */
    private fun askInstall() {
        val r = Updater.ready(this) ?: return
        val built = DateFormat.getDateTimeInstance(DateFormat.MEDIUM, DateFormat.SHORT).format(Date(ChatTime.buildMs(r.code)))
        AlertDialog.Builder(this)
            .setTitle("Install the update?")
            .setMessage("Build ${r.name}, made $built.\n\nThe phone can ask you to confirm the install, or show a warning of Google Play Protect. The app starts again after the install.")
            .setPositiveButton("Install") { _, _ ->
                work.execute {
                    val result = runCatching { Updater.install(applicationContext) }
                    result.exceptionOrNull()?.let { e ->
                        Updater.failed(applicationContext, e.message ?: e.toString())
                        runOnUiThread { Toast.makeText(this, "The install did not start: ${e.message ?: e}", Toast.LENGTH_LONG).show() }
                    }
                }
            }
            .setNegativeButton("Later", null)
            .show()
    }

    private var updateBanner: View? = null
    /** The status line of the conversation page. */
    private var chatStatus: TextView? = null

    /** Shows a line at the top of the conversation while a downloaded build waits. */
    private fun showUpdateReady() {
        val bar = noticeBar ?: return
        updateBanner?.let { (it.parent as? LinearLayout)?.removeView(it) }
        updateBanner = null
        val r = Updater.ready(this) ?: return
        val box = ui.card(ui.text("An update is ready", 14f, bold = true), ui.text("Build ${r.name}. The app installs it when you say so.", 13f, ui.p.muted))
        box.background = ui.shape(ui.p.notice, 14)
        box.addView(ui.button("Install", Kind.LINK) { askInstall() }.apply { gravity = Gravity.END; minHeight = 0; setPadding(0, ui.dp(6), 0, 0) })
        updateBanner = box
        bar.addView(box, 0)
    }

    /** The version of the app, the time of its build, and the server. */
    private fun about() {
        val info = packageManager.getPackageInfo(packageName, 0)
        val built = ChatTime.built(info.longVersionCode)
        val col = ui.column(20)
        for ((name, value) in listOf(
            "Version" to "${info.versionName} (${info.longVersionCode})",
            "Built" to built,
            "Server" to settings.server.ifEmpty { "not set" },
            "Signed in as" to settings.identity.ifEmpty { "not signed in" },
        )) {
            col.addView(ui.text(name, 12f, ui.p.muted).apply { setPadding(0, ui.dp(8), 0, 0) })
            col.addView(ui.text(value, 16f).apply { setTextIsSelectable(true) })
        }
        AlertDialog.Builder(this).setTitle("Magi").setView(col).setPositiveButton("Close", null).show()
    }

    /** The names of the personas, the one of the open conversation first. */
    internal fun personaNames(): List<String> = (personas.filter { it.id == persona } + personas.filter { it.id != persona }).map { it.name }

    internal fun personaName(id: String) = if (Feed.readOnly(id)) Feed.NAME
        else personas.firstOrNull { it.id == id }?.name ?: id.removePrefix("persona:").replaceFirstChar { it.uppercase() }

    internal fun day(ms: ULong) = DateFormat.getDateTimeInstance(DateFormat.MEDIUM, DateFormat.SHORT).format(Date(ms.toLong()))

    private fun showConversation(id: String = persona) {
        // The feed has no text, no talk, and no voice: it is not the persona of talk.
        if (Feed.readOnly(id)) {
            showFeed()
            return
        }
        readGen++
        back = null
        persona = id
        settings.lastTab = "Talk"
        settings.lastPersona = id
        // Speech with no name goes to the persona on the screen. An open
        // conversation stays with its persona.
        if (!Talk.conversationOpen) Talk.persona = id
        lastSeq = 0UL
        shown.clear()
        lastAuthor = null
        lastShownMs = 0L
        lastId = null
        // A short conversation stays at the bottom, next to the field.
        messages = ui.column().apply { setPadding(ui.dp(10), ui.dp(8), ui.dp(10), ui.dp(8)); gravity = Gravity.BOTTOM }
        scroll = ScrollView(this).apply { isFillViewport = true; addView(messages, LayoutParams(MATCH_PARENT, WRAP_CONTENT)) }
        // A new bubble keeps the newest text in view when the person reads
        // the end of the conversation, and not when the person reads above.
        // The keyboard makes the list shorter: the end stays in view.
        scroll.addOnLayoutChangeListener { _, _, top, _, bottom, _, oldTop, _, oldBottom ->
            if (bottom - top < oldBottom - oldTop) scroll.post { scroll.scrollTo(0, messages.height) }
        }
        messages.addOnLayoutChangeListener { _, _, _, _, bottom, _, _, _, oldBottom ->
            if (bottom != oldBottom && scroll.scrollY + scroll.height >= oldBottom - ui.dp(120)) scroll.post { scroll.scrollTo(0, messages.height) }
        }
        val input = ui.field("Message", lines = true).apply { layoutParams = LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f) }
        val status = ui.text("", 13f, ui.p.muted).apply { setPadding(ui.dp(16), 0, ui.dp(16), ui.dp(4)); visibility = View.GONE }
        // The line is there only when it has a text.
        status.addTextChangedListener(object : TextWatcher {
            override fun beforeTextChanged(s: CharSequence?, a: Int, b: Int, c: Int) {}
            override fun onTextChanged(s: CharSequence?, a: Int, b: Int, c: Int) {}
            override fun afterTextChanged(s: Editable?) { status.visibility = if (s.isNullOrEmpty()) View.GONE else View.VISIBLE }
        })
        val working = ui.row().apply {
            setPadding(ui.dp(12), ui.dp(8), ui.dp(14), ui.dp(8))
            background = ui.bubble(ui.p.raised, false)
            addView(ProgressBar(this@MainActivity, null, android.R.attr.progressBarStyleSmall))
            addView(ui.text("${personaName(persona)} is working on it", 14f, ui.p.muted).apply { setPadding(ui.dp(10), 0, 0, 0); workingText = this })
        }
        val workingWrap = FrameLayout(this).apply {
            visibility = View.GONE
            setPadding(ui.dp(10), 0, ui.dp(10), ui.dp(6))
            addView(working, FrameLayout.LayoutParams(WRAP_CONTENT, WRAP_CONTENT))
        }
        workingRow = workingWrap
        waitingSince = 0L
        chatStatus = status
        val mic = ui.icon(R.drawable.ic_mic, "Hands-free talk", bg = ui.p.raised) { toggleMic() }
        val send = ui.icon(R.drawable.ic_send, "Send", tint = ui.p.onAccent, bg = ui.p.accent) {
            val text = input.text.toString().trim()
            if (text.isNotEmpty()) {
                input.setText("")
                Talk.voiceTurn = false
                Talk.say(SayRequest(persona = persona, text = text, speakReply = settings.speakReplies)) { status.text = it }
            }
        }
        for (b in listOf(mic, send)) (b.layoutParams as LinearLayout.LayoutParams).leftMargin = ui.dp(6)
        micButton = mic
        updateMic()
        val personaRow = ui.row().apply { setPadding(ui.dp(12), 0, ui.dp(12), ui.dp(6)) }
        val composer = ui.row().apply {
            gravity = Gravity.BOTTOM
            setPadding(ui.dp(10), ui.dp(4), ui.dp(10), ui.dp(8))
            addView(input); addView(mic); addView(send)
        }
        val bar0 = ui.column().apply { setPadding(ui.dp(10), 0, ui.dp(10), 0) }
        noticeBar = bar0
        noticeViews.clear()
        allNotices = false
        moreNotices = null
        val held0 = ui.column().apply { setPadding(ui.dp(10), 0, ui.dp(10), 0) }
        heldBar = held0
        val root = ui.column().apply {
            addView(topBar(personaName(persona), avatar = true))
            addView(HorizontalScrollView(this@MainActivity).apply { isHorizontalScrollBarEnabled = false; addView(personaRow) })
            // The open list of notices takes at most the half of the page and scrolls.
            addView(object : ScrollView(this@MainActivity) {
                override fun onMeasure(w: Int, h: Int) {
                    val max = resources.displayMetrics.heightPixels * 2 / 5
                    super.onMeasure(w, View.MeasureSpec.makeMeasureSpec(max, View.MeasureSpec.AT_MOST))
                }
            }.apply { addView(bar0) })
            // The held calls wait for the person above the conversation; at most a third of the page.
            addView(object : ScrollView(this@MainActivity) {
                override fun onMeasure(w: Int, h: Int) {
                    val max = resources.displayMetrics.heightPixels / 3
                    super.onMeasure(w, View.MeasureSpec.makeMeasureSpec(max, View.MeasureSpec.AT_MOST))
                }
            }.apply { addView(held0) })
            addView(scroll, LinearLayout.LayoutParams(MATCH_PARENT, 0, 1f))
            addView(workingWrap)
            addView(status)
            addView(composer)
            addView(nav("Talk"))
        }
        show(root)
        Attention.start(this)
        askPermissions()
        val gen = readGen
        background(status) {
            loadPersonas()
            // The tabs come from the role of the last visit. A changed role builds the page again.
            val operator = runCatching { client().magi.getAccess(GetAccessRequest()).operator }.getOrDefault(settings.operator)
            if (operator != settings.operator) {
                settings.operator = operator
                runOnUiThread { if (gen == readGen) showConversation() }
                return@background
            }
            val first = client().magi.read(ReadRequest(persona = persona, beforeSeq = 1UL shl 52, limit = 50UL))
            runOnUiThread {
                if (gen != readGen) return@runOnUiThread
                choose(personaRow, persona)
                val name = personaName(persona)
                barTitle?.text = name
                barAvatar?.text = name.take(1).uppercase()
                workingText?.text = "$name is working on it"
                input.hint = "Message $name"
                first.messages.forEach { show(it, false) }
                lastSeq = first.lastSeq
                follow(gen)
                talkView.talkChanged()
            }
            loadHeld(gen)
        }
    }

    /**
     * Reads the open held calls of the persona on the screen and shows them
     * above the conversation, each with Confirm and Reject. Worker thread.
     */
    private fun loadHeld(gen: Int) {
        val calls = try {
            Held.of(client().magi.listHeldCalls(ListHeldCallsRequest(persona = persona)).calls, persona)
        } catch (_: Exception) {
            // The conversation works without them; the next message reads them again.
            return
        }
        runOnUiThread {
            val bar = heldBar ?: return@runOnUiThread
            if (gen != readGen) return@runOnUiThread
            bar.removeAllViews()
            calls.forEach { bar.addView(heldView(it, gen)) }
        }
    }

    /** A held call: who wants it and why it waits, the tool, the call in short, and the buttons. */
    private fun heldView(c: HeldCall, gen: Int): View {
        val box = ui.card(
            ui.text(Held.head(c, personaName(c.persona)), 14f, bold = true),
            ui.text(Held.tool(c), 12f, ui.p.muted).apply { setTextIsSelectable(true); setPadding(0, ui.dp(4), 0, 0) },
            ui.text(c.summary, 14f).apply { setTextIsSelectable(true); setPadding(0, ui.dp(4), 0, 0) },
            ui.text("Waits until ${day(c.expiresMs)}.", 12f, ui.p.muted).apply { setPadding(0, ui.dp(4), 0, 0) },
        )
        box.background = ui.shape(ui.p.notice, 14)
        val status = chatStatus
        // The request goes with the token of the person. A refusal (the call
        // expired, or another device confirmed it) shows in the status line.
        fun decide(confirm: Boolean) = background(status) {
            try {
                if (confirm) client().magi.confirmHeldCall(ConfirmHeldCallRequest(id = c.id))
                else client().magi.rejectHeldCall(RejectHeldCallRequest(id = c.id))
            } finally {
                loadHeld(gen)
            }
        }
        val row = ui.row()
        row.addView(ui.button(Held.CONFIRM, Kind.PRIMARY) { decide(true) })
        row.addView(ui.gap(8))
        row.addView(ui.button(Held.REJECT, Kind.TONAL) { decide(false) })
        box.addView(ui.gap(10))
        box.addView(actions(row))
        return box
    }

    /** Reads the personas. Worker thread. */
    private fun loadPersonas() {
        personas = runCatching { client().magi.listPersonas(ListPersonasRequest()).personas }.getOrDefault(emptyList())
        // The names of the personas are the wake names. The feed has no wake name.
        Talk.setPersonas(personas.associate { it.id to it.name })
    }

    /** The persona choice: a chip for each persona and one for the feed. current is the open entry. */
    private fun choose(row: LinearLayout, current: String) {
        row.removeAllViews()
        for ((id, name) in Feed.entries(personas)) {
            if (row.childCount > 0) row.addView(ui.gap(8))
            row.addView(ui.chip(name, id == current) { if (id != current) showConversation(id) })
        }
    }

    /** The readGen of the feed on the screen; a new notice of the feed reads it again. */
    private var feedGen = -1

    /**
     * The system feed: the notices of Magi about its own health, the newest
     * first. It is read-only: no text, no microphone, and no voice settings.
     * The person still talks with the persona of the last talk.
     */
    private fun showFeed() {
        readGen++
        val gen = readGen
        feedGen = gen
        // The app opens the feed again after a start (also after a refresh of the sign in).
        settings.lastTab = "Feed"
        chatStatus = null
        micButton = null
        back = { showConversation() }
        val personaRow = ui.row().apply { setPadding(ui.dp(12), 0, ui.dp(12), ui.dp(6)) }
        choose(personaRow, Feed.ID)
        val status = note("Loading...")
        val list = ui.column()
        val col = ui.column(14).apply {
            addView(note("Magi tells about its own health here. Nobody answers here."))
            addView(status)
            addView(list)
        }
        show(ui.column().apply {
            addView(topBar(Feed.NAME))
            addView(HorizontalScrollView(this@MainActivity).apply { isHorizontalScrollBarEnabled = false; addView(personaRow) })
            addView(ScrollView(this@MainActivity).apply { addView(col) }, LinearLayout.LayoutParams(MATCH_PARENT, 0, 1f))
            addView(nav("Talk"))
        })
        // Not each notice of the feed comes to the app (a low one is only an
        // entry): read the feed each minute while it is on the screen.
        work.execute {
            while (gen == readGen) {
                try {
                    if (personas.isEmpty()) loadPersonas()
                    val notices = Feed.newestFirst(client().magi.listNotices(ListNoticesRequest(persona = Feed.ID, limit = 200UL)).notices)
                    runOnUiThread {
                        if (gen != readGen) return@runOnUiThread
                        choose(personaRow, Feed.ID)
                        status.text = if (notices.isEmpty()) "Magi told nothing about its health yet." else ""
                        list.removeAllViews()
                        notices.forEach { list.addView(feedView(it)) }
                    }
                } catch (e: Exception) {
                    if (e is RpcException && e.code == 401) {
                        runOnUiThread { signOut("Your sign in ended. Sign in again.") }
                        return@execute
                    }
                    runOnUiThread { if (gen == readGen) status.text = "Could not read the feed: ${e.message ?: e}" }
                }
                // The activity ends (shutdownNow): an exception out of the task stops the app.
                try { Thread.sleep(60_000) } catch (_: InterruptedException) { return@execute }
            }
        }
    }

    /** A notice of the feed: its urgency, time, title, and text. */
    private fun feedView(n: Notice): View {
        val color = when (n.urgency) { "page", "high" -> ui.p.danger; "normal" -> ui.p.accent; else -> ui.p.muted }
        val head = ui.row().apply {
            addView(ui.text(Feed.urgency(n.urgency), 12f, color, bold = true))
            addView(ui.gap(8))
            addView(ui.text(day(n.createdMs), 12f, ui.p.muted))
        }
        return ui.card(
            head,
            ui.text(n.title, 16f, bold = true).apply { setPadding(0, ui.dp(4), 0, 0) },
            ui.text(n.text, 14f).apply { setTextIsSelectable(true); setPadding(0, ui.dp(2), 0, 0) },
        )
    }

    /** The line that tells what the microphone waits for. */
    private fun listeningText(): String = when {
        !Talk.on -> Talk.micProblem
        Talk.conversationOpen -> "In a conversation: talk with no name. \u201cGoodbye\u201d or \u201cEnd of line\u201d ends it."
        Talk.modelsFailed -> "The voice models did not load on this phone. Magi finds the name in the words of each turn, so each turn goes to Magi."
        !settings.wakeWord -> "Hands-free: talk at any time. Talk over Magi to stop it."
        Talk.hasModels && !Talk.prints.enrolled -> "Listening for a name: \u201cHey, ${personaName(persona)}\u201d. Teach Magi your voice in the menu, and it hears only you."
        else -> "Listening for a name: \u201cHey, ${personaName(persona)}, \u2026\u201d. Magi keeps nothing of other talk."
    }

    /**
     * Asks one time for each permission that the app needs, after sign-in:
     * the notifications, and the microphone while hands-free talk is on (the
     * default). Android shows one request at a time, so both go in one
     * request. A short line tells first why the app wants the microphone.
     */
    private fun askPermissions() {
        val ask = ArrayList<String>()
        if (Build.VERSION.SDK_INT >= 33 && checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED && !settings.askedNotify) {
            settings.askedNotify = true
            ask.add(Manifest.permission.POST_NOTIFICATIONS)
        }
        if (!settings.askMicNow(checkSelfPermission(Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED)) {
            if (ask.isNotEmpty()) requestPermissions(ask.toTypedArray(), NOTIFY_REQUEST)
            return
        }
        ask.add(0, Manifest.permission.RECORD_AUDIO)
        android.util.Log.i("MagiTalk", "asks for the microphone: hands-free talk is on")
        AlertDialog.Builder(this).setTitle("Hands-free talk").setMessage(MIC_WHY)
            .setPositiveButton("Continue", null)
            .setOnDismissListener { requestPermissions(ask.toTypedArray(), LISTEN_REQUEST) }
            .show()
    }

    /**
     * Turns hands-free talk on or off. The app keeps the choice: it turns
     * the microphone on again when it starts, and it listens for the names
     * of the personas with the app in the background. Hands-free talk is on
     * until the person turns it off here.
     */
    private fun toggleMic() {
        if (checkSelfPermission(Manifest.permission.RECORD_AUDIO) != PackageManager.PERMISSION_GRANTED) {
            requestPermissions(arrayOf(Manifest.permission.RECORD_AUDIO), MIC_REQUEST)
            return
        }
        if (Talk.on) Talk.stop() else {
            val problem = Talk.start()
            if (problem != null) chatStatus?.text = problem
            else if (!AssistantService.active(this) && !settings.askedAssistant) {
                settings.askedAssistant = true
                showAssistant()
            }
        }
        talkView.talkChanged()
    }

    /** The microphone button shows the state: off, listening, or hearing the person. */
    private fun updateMic() {
        val mic = micButton ?: return
        val on = Talk.on
        val hearing = Talk.hearing
        mic.background = ui.shape(if (!on) ui.p.raised else if (hearing) ui.p.danger else ui.p.accent, 22)
        mic.imageTintList = ColorStateList.valueOf(if (on) ui.p.onAccent else ui.p.text)
        mic.contentDescription = if (!on) "Hands-free talk" else if (hearing) "Hearing you" else "Listening"
    }

    /** What Talk tells the open screen. Main thread. */
    private val talkView = object : Talk.View {
        override fun talkChanged() {
            updateMic()
            val status = chatStatus ?: return
            // The line stays when it shows the progress or the failure of a message.
            val t = status.text.toString()
            if (t.isEmpty() || t == lastListening) {
                lastListening = listeningText()
                status.text = lastListening
            }
        }
        override fun tookTurn(persona: String) {
            if (persona.isNotEmpty() && persona != this@MainActivity.persona && chatStatus != null && settings.lastTab == "Talk") showConversation(persona)
        }
        override fun talkStatus(text: String) {
            chatStatus?.text = text
            if (text.isEmpty()) talkChanged()
        }
        override fun notice(n: Notice) {
            addNotice(n)
            if (Feed.readOnly(n.persona) && feedGen == readGen) showFeed()
        }
        override fun noticeClosed(id: String) = removeNotice(id)
        override fun signedOut() = signOut("Your sign in ended. Sign in again.")
    }
    private var lastListening = ""

    /** Tells the person how Magi becomes the assistant app, and opens the setting of the phone. */
    internal fun showAssistant() {
        val active = AssistantService.active(this)
        val text = if (active) "Magi is the assistant app of this phone. It listens for the names of the personas after the phone starts and with the app closed, and the assistant gesture of the phone opens a conversation."
        else "Android gives the microphone to an app in the background only when it is the assistant app of the phone. As the assistant app, Magi listens for the names of the personas after the phone starts and with the app closed.\n\nIn the setting that opens, select Magi as the digital assistant app."
        val d = android.app.AlertDialog.Builder(this).setTitle("Assistant app").setMessage(text)
        if (active) d.setPositiveButton("OK", null) else {
            d.setNegativeButton("Not now", null)
            d.setPositiveButton("Open the setting") { _, _ ->
                val opened = listOf(android.provider.Settings.ACTION_VOICE_INPUT_SETTINGS, android.provider.Settings.ACTION_MANAGE_DEFAULT_APPS_SETTINGS).any {
                    runCatching { startActivity(Intent(it)) }.isSuccess
                }
                if (!opened) Toast.makeText(this, "Open the settings of the phone: Apps, Default apps, Digital assistant app.", Toast.LENGTH_LONG).show()
            }
        }
        d.show()
    }

    /** Long-polls the stream and shows new messages until the view changes. */
    private fun follow(gen: Int) {
        work.execute {
            while (gen == readGen) {
                try {
                    val r = client().magi.read(ReadRequest(persona = persona, afterSeq = lastSeq, limit = 100UL, waitMs = 25_000UL))
                    if (gen != readGen) return@execute
                    if (r.messages.isNotEmpty()) {
                        lastSeq = r.messages.last().seq
                        runOnUiThread { if (gen == readGen) r.messages.forEach { show(it, true) } }
                        // A reply can say that a call waits for the person.
                        if (r.messages.any { it.authorKind == "persona" }) loadHeld(gen)
                    }
                } catch (e: Exception) {
                    if (e is RpcException && e.code == 401) {
                        runOnUiThread { signOut("Your sign in ended. Sign in again.") }
                        return@execute
                    }
                    Thread.sleep(3_000)
                }
            }
        }
    }

    /**
     * A message as a bubble: on the right for the person who uses the app,
     * on the left for each other author. named puts the author above the
     * text. A compact bubble is for a dialog or a card: it has the author
     * and the date, and no actions.
     */
    internal fun messageView(m: Message, compact: Boolean = false, named: Boolean = true, right: Boolean? = null, onPlay: (() -> Unit)? = null): LinearLayout {
        val own = m.authorKind == "human" && m.author == settings.subject
        // right puts a bubble on a side by a rule of the caller (an admin view).
        val mine = right ?: own
        // A line of Magi itself ("Conversation ended") is not a turn: it is in the middle, as a day line.
        if (m.authorKind == "system" && !compact) {
            return LinearLayout(this).apply {
                gravity = Gravity.CENTER_HORIZONTAL
                addView(ui.text(m.text, 12f, ui.p.muted).apply {
                    background = ui.shape(ui.p.surface, 12)
                    setPadding(ui.dp(12), ui.dp(4), ui.dp(12), ui.dp(4))
                    maxWidth = (resources.displayMetrics.widthPixels * 0.86f).toInt()
                })
            }
        }
        val who = when (m.authorKind) {
            "human" -> if (own) "You" else m.author.removePrefix("user:")
            "persona" -> personaName(m.persona.ifEmpty { m.author })
            else -> m.author
        }
        val fg = if (mine) ui.p.onMine else ui.p.text
        val soft = if (mine) ui.p.onMineMuted else ui.p.muted
        val width = (resources.displayMetrics.widthPixels * 0.78f).toInt()
        val box = ui.column().apply {
            background = ui.bubble(if (mine) ui.p.mine else ui.p.raised, mine)
            setPadding(ui.dp(12), ui.dp(8), ui.dp(12), ui.dp(7))
        }
        if (compact || (named && !mine)) box.addView(ui.text(who, 13f, if (mine) soft else ui.p.accent, bold = true))
        for (l in m.links) {
            if (l.kind == "reply-to" && shown.containsKey(l.target.ref)) continue
            // The bubble above is the message that this one answers: no quote.
            if (!compact && l.target.kind == "utterance" && l.target.ref == lastId) continue
            box.addView(aboutView(l, soft, width))
        }
        val text = ui.text(ui.linked(m.text), 16f, fg).apply {
            maxWidth = width
            // A touch on a link opens it. A long touch on the text is the long touch on the bubble.
            if (!compact && text is android.text.Spanned) {
                movementMethod = android.text.method.LinkMovementMethod.getInstance()
                setLinkTextColor(if (mine) ui.p.onMine else ui.p.accent)
                setOnLongClickListener { audit(m); true }
            }
        }
        if (onPlay == null) box.addView(text) else box.addView(ui.row().apply {
            gravity = Gravity.TOP
            addView(ui.icon(R.drawable.ic_play, "Play", tint = fg, bg = if (mine || ui.p.dark) 0x22FFFFFF else 0x14000000, size = 34) { onPlay() })
            addView(text.apply { maxWidth = width - ui.dp(44); setPadding(ui.dp(10), 0, 0, 0) })
        })
        // A page that a persona made opens in the browser (the web client
        // shows it at /#/page/<id>).
        if (!compact) for (r in m.refs) {
            if (r.kind != "page") continue
            box.addView(ui.button("Open page: ${r.title ?: "page"}", Kind.LINK) {
                startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(settings.server.trimEnd('/') + "/#/page/" + Uri.encode(r.ref))))
            }.apply { gravity = Gravity.START; setPadding(0, ui.dp(6), 0, ui.dp(2)); minHeight = 0 })
        }
        val meta = mutableListOf(if (compact) day(m.createdMs) else ChatTime.clock(m.createdMs.toLong()))
        if (m.visibility == "shared") meta.add("shared")
        box.addView(ui.text(meta.joinToString(" · "), 11f, soft).apply { gravity = Gravity.END; maxWidth = width; setPadding(0, ui.dp(2), 0, 0) },
            LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT))
        if (!compact) box.setOnLongClickListener { audit(m); true }
        return LinearLayout(this).apply {
            gravity = if (mine) Gravity.END else Gravity.START
            addView(box, LinearLayout.LayoutParams(WRAP_CONTENT, WRAP_CONTENT))
        }
    }

    /** A link of a message to an earlier one, as a quote at the top of the bubble. */
    private fun aboutView(l: MessageLink, color: Int, width: Int): TextView {
        val label = l.kind.replace('-', ' ')
        val target = when {
            l.target.kind == "utterance" -> "“${l.snippet ?: "earlier message"}”"
            else -> "${l.target.kind.replace('-', ' ')} ${l.target.title ?: l.target.ref}"
        }
        return ui.text("$label: $target", 12f, color).apply {
            maxWidth = width
            maxLines = 3
            ellipsize = android.text.TextUtils.TruncateAt.END
            background = ui.shape(if (ui.p.dark) 0x1FFFFFFF else 0x14000000, 8)
            setPadding(ui.dp(8), ui.dp(4), ui.dp(8), ui.dp(4))
            layoutParams = LinearLayout.LayoutParams(WRAP_CONTENT, WRAP_CONTENT).apply { bottomMargin = ui.dp(4) }
            if (l.target.kind == "utterance") setOnClickListener { goTo(l.target.ref) }
        }
    }

    /** Shows an earlier message: in place when it is on the page, else with its trace. */
    private fun goTo(id: String) {
        shown[id]?.let { v -> scroll.post { scroll.smoothScrollTo(0, v.top) }; return }
        background(null) {
            val t = client().magi.trace(TraceRequest(message = id, direction = "both", depth = 2UL))
            runOnUiThread {
                val col = ui.column(16)
                t.messages.sortedBy { it.createdMs }.forEach { col.addView(messageView(it, true)) }
                AlertDialog.Builder(this).setTitle("Context").setView(ScrollView(this).apply { addView(col) }).setPositiveButton("Close", null).show()
            }
        }
    }

    private fun show(m: Message, live: Boolean) {
        if (shown.containsKey(m.id)) return
        val audio = m.audio
        // A notice is said by the notice flow (Talk.notice), not as a reply.
        val spoken = m.authorKind == "persona" && (m.modality == "voice" || m.modality == "notice")
        val play: (() -> Unit)? = if (spoken || audio != null) ({ if (spoken) Talk.speak(m.id, m.text, again = true) else playAudio(audio!!) }) else null
        val ms = m.createdMs.toLong()
        if (lastShownMs == 0L || ChatTime.otherDay(lastShownMs, ms)) {
            messages.addView(ui.text(ChatTime.day(ms), 12f, ui.p.muted).apply {
                background = ui.shape(ui.p.surface, 12)
                setPadding(ui.dp(12), ui.dp(4), ui.dp(12), ui.dp(4))
            }, LinearLayout.LayoutParams(WRAP_CONTENT, WRAP_CONTENT).apply { gravity = Gravity.CENTER_HORIZONTAL; topMargin = ui.dp(12); bottomMargin = ui.dp(2) })
            lastAuthor = null
        }
        // Bubbles of one author in a row are a group. The stream of a persona
        // does not name that persona on each group.
        val author = "${m.authorKind}:${m.author}:${m.persona}"
        val own = m.authorKind == "persona" && m.persona.ifEmpty { m.author } == persona
        val box = messageView(m, named = author != lastAuthor && !own, onPlay = play)
        // Talk speaks a reply to a voice message, or when spoken replies are on.
        if (live) Talk.arrived(m)
        shown[m.id] = box
        messages.addView(box, LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT).apply { topMargin = ui.dp(if (author == lastAuthor) 2 else 10) })
        lastAuthor = author
        lastShownMs = ms
        lastId = m.id
        // A reply links to the message; a notice does not answer one.
        if (m.authorKind == "human") waitingSince = m.createdMs.toLong()
        else if (m.authorKind == "persona" && m.modality != "notice") waitingSince = 0L
        updateWorking()
    }

    /** Shows the working row for 3 minutes after a message of a person, until a reply comes. */
    private fun updateWorking() {
        main.removeCallbacks(hideWorking)
        main.removeCallbacks(pollActivity)
        val now = System.currentTimeMillis()
        val left = if (waitingSince > 0) waitingSince + WORKING_MS - now else 0L
        // A long look up keeps the row while the activity says that Magi works.
        val active = waitingSince > 0 && now - activitySeen < 60_000L
        workingRow?.visibility = if (left > 0 || active) View.VISIBLE else View.GONE
        if (left > 0) main.postDelayed(hideWorking, left)
        if (waitingSince > 0 && now - waitingSince < 30 * 60_000L) main.postDelayed(pollActivity, 2500)
        if (waitingSince == 0L) workingText?.text = "${personaName(persona)} is working on it"
    }

    /** Reads what Magi does now ("checking the calendar") for the working row. */
    private fun readActivity() {
        if (waitingSince == 0L) return
        background(null) {
            val a = client().magi.activity(ActivityRequest(persona = persona))
            runOnUiThread {
                if (a.working) {
                    activitySeen = System.currentTimeMillis()
                    workingText?.text = "${personaName(persona)} is ${a.text ?: "working on it"}"
                }
                updateWorking()
            }
        }
    }

    /** The actions of a message: copy it, and see its links and who can read it, for correction. */
    private fun audit(m: Message) {
        background(null) {
            val links = client().magi.listLinks(ListLinksRequest(message = m.id, all = true)).links
            runOnUiThread {
                val col = ui.column(16)
                lateinit var dialog: AlertDialog
                col.addView(ui.button("Copy the text") {
                    getSystemService(ClipboardManager::class.java).setPrimaryClip(ClipData.newPlainText("Magi", m.text))
                    dialog.dismiss()
                })
                m.generatedBy?.let { col.addView(ui.text("Made by $it", 13f, ui.p.muted).apply { setPadding(0, ui.dp(12), 0, 0) }) }
                col.addView(ui.text(if (links.isEmpty()) "No links." else "Links", 14f, ui.p.muted).apply { setPadding(0, ui.dp(16), 0, 0) })
                for (l in links) {
                    col.addView(ui.text("${l.kind} → ${l.snippet?.let { "“$it”" } ?: (l.target.title ?: l.target.ref)}", 15f).apply { setPadding(0, ui.dp(10), 0, 0) })
                    col.addView(ui.text("${l.state}, by ${l.author.substringAfter(':')}, ${(l.confidence * 100).toInt()}%", 12f, ui.p.muted).apply { setPadding(0, 0, 0, ui.dp(6)) })
                    if (l.state == "current" || l.state == "tentative") col.addView(ui.button("Not related") {
                        background(null) { client().magi.unlink(UnlinkRequest(link = l.id)) }
                        dialog.dismiss()
                    })
                }
                val p = personas.firstOrNull { it.id == m.persona.ifEmpty { persona } }
                if (p != null && p.sharing != "never") {
                    val other = if (m.visibility == "shared") "private" else "shared"
                    col.addView(ui.text("Visibility: ${m.visibility}" + if (m.visibilityBy.isEmpty()) " (not classified yet)" else " (by ${m.visibilityBy.substringAfter(':')})", 14f, ui.p.muted)
                        .apply { setPadding(0, ui.dp(16), 0, ui.dp(6)) })
                    col.addView(ui.button(if (other == "shared") "Share with the household" else "Make private") {
                        background(null) { client().magi.setVisibility(SetVisibilityRequest(message = m.id, visibility = other)) }
                        dialog.dismiss()
                    })
                }
                dialog = AlertDialog.Builder(this).setView(ScrollView(this).apply { addView(col) }).setPositiveButton("Close", null).show()
            }
        }
    }

    // --- Review -------------------------------------------------------------

    /**
     * The questions of the librarian. It asks only when it is not sure; each
     * answer becomes an example for it and moves the level at which it asks.
     */
    private fun showReviews() {
        val list = ui.column()
        val status = note("Loading...")
        page("Review", "Review", status, list)
        background(status) {
            val reviews = client().magi.listReviews(ListReviewsRequest(limit = 50UL)).reviews
            runOnUiThread {
                status.text = if (reviews.isEmpty()) "Nothing to review. The librarian asks here when it is not sure how a message relates to an earlier one, or who can read it." else ""
                for (r in reviews) list.addView(reviewView(r, list, status))
            }
        }
    }

    private fun reviewView(r: ReviewItem, list: LinearLayout, status: TextView): View {
        val box = ui.card(ui.text(r.question, 16f, bold = true), ui.text("${(r.confidence * 100).toInt()}% sure", 12f, ui.p.muted).apply { setPadding(0, 0, 0, ui.dp(8)) })
        box.addView(messageView(r.message, true))
        r.target?.let {
            box.addView(ui.text("Earlier", 12f, ui.p.muted).apply { setPadding(0, ui.dp(8), 0, ui.dp(4)) })
            box.addView(messageView(it, true))
        }
        val why = ui.field("Why (optional)")
        fun answer(a: String) = background(status) {
            client().magi.answerReview(AnswerReviewRequest(id = r.id, answer = a, note = why.text.toString().ifBlank { null }))
            runOnUiThread { list.removeView(box) }
        }
        val row = ui.row()
        for (c in r.choices) {
            val label = when {
                r.task == "visibility" -> if (c == "shared") "Household" else "Only me"
                c == "unrelated" -> "Not related"
                else -> "Yes"
            }
            row.addView(ui.button(label, if (label == "Yes") Kind.PRIMARY else Kind.TONAL) { answer(c) })
            row.addView(ui.gap(8))
        }
        row.addView(ui.button("Skip", Kind.LINK) { answer("dismiss") })
        box.addView(ui.gap(10))
        box.addView(why)
        box.addView(ui.gap(10))
        box.addView(actions(row))
        return box
    }

    /**
     * Requests that the egress proxy blocked for review. Only admins see
     * them. A decision is a rule for the next such requests. Placeholders
     * stand in for secrets, so a review never shows a secret.
     */
    private fun showNetwork() {
        val list = ui.column()
        val status = note("Loading...")
        page("Network", "Network reviews", status, list)
        background(status) {
            val reviews = client().magi.listEgressReviews(ListEgressReviewsRequest(limit = 100UL)).reviews
            runOnUiThread {
                status.text = if (reviews.isEmpty()) "No open reviews." else "The egress proxy blocked these requests of tasks. Your decision is a rule for the next such requests."
                for (r in reviews) list.addView(netReviewView(r, list, status))
            }
        }
    }

    private fun netReviewView(r: EgressReview, list: LinearLayout, status: TextView): View {
        val host = r.destination.removeSuffix(":443")
        val box = ui.card(
            ui.text(if (r.kind == "destination") r.destination else "${r.method} ${r.url}", 16f, bold = true).apply { setTextIsSelectable(true) },
            ui.text("${r.reason} (${r.by}; ${r.count} times, last ${day(r.lastMs)}; ${r.owner})", 13f, ui.p.muted).apply { setPadding(0, ui.dp(4), 0, 0) },
        )
        if (r.headers.isNotEmpty() || r.body.isNotEmpty()) {
            val body = try {
                Charsets.UTF_8.newDecoder().decode(java.nio.ByteBuffer.wrap(r.body)).toString()
            } catch (e: java.nio.charset.CharacterCodingException) { "(binary body, ${r.body.size} bytes)" }
            box.addView(ui.text((r.headers.map { "${it.name}: ${it.value}" } + listOf("", body)).joinToString("\n").trim(), 12f, ui.p.muted).apply {
                typeface = Typeface.MONOSPACE
                setTextIsSelectable(true)
                background = ui.shape(ui.p.bg, 8)
                setPadding(ui.dp(8), ui.dp(6), ui.dp(8), ui.dp(6))
                layoutParams = LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT).apply { topMargin = ui.dp(8) }
            })
        }
        val why = ui.field("Note (optional)")
        fun decide(d: String) = background(status) {
            val res = client().magi.decideEgressReview(DecideEgressReviewRequest(id = r.id, decision = d, note = why.text.toString().ifBlank { null }))
            runOnUiThread {
                list.removeView(box)
                status.text = res.rule?.let { "Rule: $it." } ?: "Dismissed. The next blocked request opens a review again."
            }
        }
        val choices = if (r.kind == "destination") listOf("Permit" to "allow-host", "Permit at layer 4" to "allow-layer4", "Block" to "block", "Dismiss" to "dismiss")
            else listOf("Allow ${r.method} to $host" to "allow-host", "Allow this path" to "allow-path", "Block" to "block", "Dismiss" to "dismiss")
        val row = ui.row()
        for ((label, d) in choices) {
            val kind = when (d) { "allow-host" -> Kind.PRIMARY; "block" -> Kind.DANGER; "dismiss" -> Kind.LINK; else -> Kind.TONAL }
            if (row.childCount > 0) row.addView(ui.gap(8))
            row.addView(ui.button(label, kind) { decide(d) })
        }
        box.addView(ui.gap(10))
        box.addView(why)
        box.addView(ui.gap(10))
        box.addView(actions(row))
        return box
    }

    private val noticeViews = HashMap<String, View>()

    private fun addNotice(n: Notice) {
        val bar = noticeBar ?: return
        if (noticeViews.containsKey(n.id)) return
        val body = ui.text(n.text, 14f).apply { maxLines = 2 }
        body.setOnClickListener { body.maxLines = if (body.maxLines == 2) 200 else 2 }
        val box = ui.card(ui.text(personaName(n.persona) + ": " + n.title, 14f, bold = true), body)
        box.background = ui.shape(ui.p.notice, 14)
        box.addView(ui.button("Dismiss", Kind.LINK) { removeNotice(n.id); background(null) { Attention.ack(this@MainActivity, client(), n.id) } }
            .apply { gravity = Gravity.END; minHeight = 0; setPadding(0, ui.dp(6), 0, 0) })
        noticeViews[n.id] = box
        // The newest notice is at the top.
        bar.addView(box, 0)
        layoutNotices()
    }

    private fun removeNotice(id: String) {
        noticeViews.remove(id)?.let { (it.parent as? LinearLayout)?.removeView(it) }
        layoutNotices()
    }

    private var allNotices = false
    private var moreNotices: View? = null

    /**
     * The conversation keeps its place: the bar shows the two newest
     * notices, and a line opens the others.
     */
    private fun layoutNotices() {
        val bar = noticeBar ?: return
        moreNotices?.let { bar.removeView(it) }
        moreNotices = null
        val boxes = (0 until bar.childCount).map { bar.getChildAt(it) }
        if (boxes.size <= NOTICES_SHOWN) allNotices = false
        boxes.forEachIndexed { i, v -> v.visibility = if (allNotices || i < NOTICES_SHOWN) View.VISIBLE else View.GONE }
        if (boxes.size > NOTICES_SHOWN) {
            val label = if (allNotices) "Show fewer notices" else "${boxes.size - NOTICES_SHOWN} more notices"
            val more = ui.button(label, Kind.LINK) { allNotices = !allNotices; layoutNotices() }.apply { minHeight = 0; setPadding(ui.dp(6), ui.dp(4), 0, ui.dp(4)) }
            moreNotices = more
            bar.addView(more)
        }
    }

    /**
     * The assistant gesture of the phone opened the app: the conversation
     * shows, and Magi listens with no name, as after "Hey, Magi".
     */
    private fun openAssist(intent: Intent?) {
        if (intent == null || (intent.action != Intent.ACTION_ASSIST && !intent.getBooleanExtra(AssistantService.EXTRA_ASSIST, false))) return
        intent.removeExtra(AssistantService.EXTRA_ASSIST)
        if (!settings.signedIn) return
        if (settings.lastTab != "Talk" || chatStatus == null) showConversation(Talk.persona)
        if (checkSelfPermission(Manifest.permission.RECORD_AUDIO) != PackageManager.PERMISSION_GRANTED) {
            requestPermissions(arrayOf(Manifest.permission.RECORD_AUDIO), MIC_REQUEST)
            return
        }
        Talk.gesture()?.let { chatStatus?.text = it }
    }

    /** Opened from a notification: show the conversation of its persona and acknowledge it. */
    private fun openNotice(intent: Intent?) {
        val id = intent?.getStringExtra(Attention.EXTRA_NOTICE) ?: return
        val p = intent.getStringExtra(Attention.EXTRA_PERSONA)
        val page = intent.getBooleanExtra(Attention.EXTRA_PAGE, false)
        intent.removeExtra(Attention.EXTRA_NOTICE)
        if (!settings.signedIn) return
        // Android opens the app for a page with no touch of the person (the
        // alarm on the screen), so that is no acknowledgement: the person
        // acknowledges a page with the button of the notice.
        if (!page) background(null) { Attention.ack(this, client(), id) }
        if (p != null && p != persona) showConversation(p)
    }

    /** Plays a sample of a voice (the voice dialog). */
    internal fun playSample(body: ByteArray, mediaType: String) = Talk.play(body, mediaType)

    private fun playAudio(digest: String) {
        background(null) {
            val a = client().magi.getAudio(GetAudioRequest(digest = digest))
            runOnUiThread { Talk.play(a.body, a.mediaType) }
        }
    }

    // --- Tasks --------------------------------------------------------------

    private fun showTasks() {
        val list = ui.column()
        val status = note("Loading...")
        page("Tasks", "Tasks", status, list)
        background(status) {
            val tasks = client().magi.listTasks(ListTasksRequest(limit = 30UL)).tasks
            runOnUiThread {
                status.text = if (tasks.isEmpty()) "No tasks yet. Ask Magi to change something." else ""
                for (t in tasks) {
                    val state = when (t.status) { "waiting" -> ui.p.accent; "failed", "blocked", "gave-up" -> ui.p.danger; else -> ui.p.muted }
                    val box = ui.card(
                        ui.text(t.title, 16f, bold = true),
                        ui.text(listOf(t.status, t.currentStep).filter { it.isNotEmpty() }.joinToString(" · "), 13f, state).apply { setPadding(0, ui.dp(2), 0, 0) },
                    )
                    t.error?.let { box.addView(ui.text(it, 13f, ui.p.danger).apply { setPadding(0, ui.dp(4), 0, 0) }) }
                    val row = ui.row()
                    fun add(v: View) { if (row.childCount > 0) row.addView(ui.gap(8)); row.addView(v) }
                    t.waitingFor?.let { prompt ->
                        box.addView(ui.text(prompt, 14f).apply { setPadding(0, ui.dp(8), 0, 0) })
                        for (outcome in t.decisions ?: listOf("approve", "reject")) {
                            add(ui.button(outcome.replaceFirstChar { it.uppercase() }, if (outcome == "approve") Kind.PRIMARY else Kind.TONAL) { decide(t.id, outcome, status) })
                        }
                    }
                    add(ui.button("Diff") { showDiff(t.id, status) })
                    // A shell in the sandbox of the task opens in the
                    // browser (the web client shows it at /#/terminal/<id>).
                    if (t.terminal == true) add(ui.button("Terminal") {
                        startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(settings.server.trimEnd('/') + "/#/terminal/" + Uri.encode(t.id))))
                    })
                    if (t.status == "running" || t.status == "waiting") add(ui.button("Stop", Kind.DANGER) { cancel(t.id, status) })
                    box.addView(ui.gap(10))
                    box.addView(actions(row))
                    list.addView(box)
                }
            }
        }
    }

    private fun showDiff(id: String, status: TextView) {
        background(status) {
            val d = client().magi.getTaskDiff(GetTaskDiffRequest(id = id))
            runOnUiThread {
                val text = TextView(this).apply {
                    text = (if (d.partial == true) "The task stopped before its checks passed. This is the state of its work directory.\n\n" else "") +
                        d.patch.ifEmpty { "No change." } + if (d.truncated) "\n[truncated]" else ""
                    typeface = Typeface.MONOSPACE
                    textSize = 11f
                    setTextIsSelectable(true)
                    setPadding(24, 24, 24, 24)
                }
                AlertDialog.Builder(this).setView(ScrollView(this).apply { addView(text) }).setPositiveButton("Close", null).show()
            }
        }
    }

    private fun decide(id: String, outcome: String, status: TextView) {
        AlertDialog.Builder(this)
            .setMessage("Record \"$outcome\" for this task?")
            .setPositiveButton(outcome) { _, _ ->
                background(status) {
                    client().magi.decide(DecideRequest(task = id, outcome = outcome))
                    runOnUiThread { showTasks() }
                }
            }
            .setNegativeButton("Cancel", null)
            .show()
    }

    /** Stops a task. For a risky step the server tells the risk, and the person must agree. */
    private fun cancel(id: String, status: TextView) {
        fun send(confirm: Boolean): Unit = background(status) {
            try {
                client().magi.cancelTask(CancelTaskRequest(task = id, confirm = confirm))
                runOnUiThread { showTasks() }
            } catch (e: RpcException) {
                val risk = e.message?.substringAfter("confirm: ", "")
                if (e.code != 409 || risk.isNullOrEmpty() || confirm) throw e
                runOnUiThread {
                    AlertDialog.Builder(this)
                        .setMessage("Stopping this task is risky: $risk\n\nStop it anyway?")
                        .setPositiveButton("Stop") { _, _ -> send(true) }
                        .setNegativeButton("Keep running", null)
                        .show()
                }
            }
        }
        AlertDialog.Builder(this)
            .setMessage("Stop this task?")
            .setPositiveButton("Stop") { _, _ -> send(false) }
            .setNegativeButton("Keep running", null)
            .show()
    }

    // --- Views --------------------------------------------------------------

    private fun label(text: String) = ui.text(text, 13f, ui.p.muted, bold = true).apply { setPadding(ui.dp(4), ui.dp(14), 0, ui.dp(6)) }

    /** The line of a list page that tells its state or a failure. */
    internal fun note(text: String) = ui.text(text, 14f, ui.p.muted).apply { setPadding(ui.dp(2), 0, ui.dp(2), ui.dp(10)) }

    /** A row of buttons that can be wider than the card. */
    internal fun actions(row: LinearLayout) = HorizontalScrollView(this).apply { isHorizontalScrollBarEnabled = false; addView(row) }

    /** A list page: the title, the views in a scroll, and the tabs. */
    internal fun page(tab: String, title: String, vararg views: View) {
        val col = ui.column(14)
        views.forEach { col.addView(it) }
        settings.lastTab = tab
        chatStatus = null
        micButton = null
        // The back button of a list page goes to the conversation.
        back = { showConversation() }
        show(ui.column().apply {
            addView(topBar(title))
            addView(ScrollView(this@MainActivity).apply { addView(col) }, LinearLayout.LayoutParams(MATCH_PARENT, 0, 1f))
            addView(nav(tab))
        })
    }

    /**
     * Shows a page inside the system bars and above the keyboard. Since
     * Android 15, apps draw behind the status bar unless they add this space.
     */
    private fun show(v: View) {
        val frame = FrameLayout(this)
        frame.setBackgroundColor(ui.p.bg)
        frame.addView(v, FrameLayout.LayoutParams(MATCH_PARENT, MATCH_PARENT))
        frame.setOnApplyWindowInsetsListener { view, insets ->
            if (Build.VERSION.SDK_INT >= 30) {
                val b = insets.getInsets(WindowInsets.Type.systemBars() or WindowInsets.Type.ime() or WindowInsets.Type.displayCutout())
                view.setPadding(b.left, b.top, b.right, b.bottom)
                // The keyboard takes the place of the tabs.
                navBar?.visibility = if (insets.isVisible(WindowInsets.Type.ime())) View.GONE else View.VISIBLE
            } else {
                @Suppress("DEPRECATION")
                view.setPadding(insets.systemWindowInsetLeft, insets.systemWindowInsetTop, insets.systemWindowInsetRight, insets.systemWindowInsetBottom)
            }
            insets
        }
        setContentView(frame)
        frame.requestApplyInsets()
    }
}
