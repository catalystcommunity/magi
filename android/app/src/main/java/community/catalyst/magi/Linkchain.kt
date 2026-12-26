package community.catalyst.magi

import community.catalyst.magi.client.linkchain.BeginLoginRequest
import community.catalyst.magi.client.linkchain.BeginLoginResponse
import community.catalyst.magi.client.linkchain.EndSessionRequest
import community.catalyst.magi.client.linkchain.ExchangeRequest
import community.catalyst.magi.client.linkchain.PollLoginRequest
import java.net.HttpURLConnection
import java.net.URL
import java.util.Base64

/**
 * Sign in through linkchain (magi/README.md, "Sign-in"). The app keeps a
 * credential (a token of the audience linkchain that lives as long as the
 * session) and exchanges it at linkchain for a token of the audience magi
 * (1 hour). Each carrier of Magi gets its token here, also the background
 * parts, so that only one exchange runs at a time. One lock of this object
 * covers each decision and its exchange, for all Settings objects and
 * threads of the process.
 */
object Linkchain {
    const val CREDENTIAL_TYPE = "urn:linkchain:token-type:credential"
    /** As the web client: a call renews the credential at most every 10 minutes. */
    const val RENEW_EVERY_MS = 10 * 60_000L

    // The CLI finds the element with the same expression (serverSignIn in magi/cmd/magi).
    private val element = Regex("""<script id="magi-signin" type="application/json">(.*?)</script>""")
    private val urlRE = Regex(""""linkchain_url"\s*:\s*"([^"]*)"""")

    /**
     * The public URL of linkchain in the page of a server: people sign in
     * there. null: the page does not give it.
     */
    fun parseSignIn(page: String): String? {
        val json = element.find(page)?.groupValues?.get(1) ?: return null
        // Go escapes "&" in JSON; the app has no JSON library.
        val url = urlRE.find(json)?.groupValues?.get(1)?.replace("\\u0026", "&")?.replace("\\/", "/")?.trimEnd('/')
        return url?.takeIf { it.isNotEmpty() }
    }

    /** Reads the URL of linkchain from the page of the server. The page needs no token. Call it off the main thread. */
    fun serverSignIn(server: String): String? {
        val c = URL(server.trimEnd('/') + "/").openConnection() as HttpURLConnection
        try {
            c.connectTimeout = 15_000
            c.readTimeout = 30_000
            c.setRequestProperty("User-Agent", "magi-android/1")
            val stream = if (c.responseCode in 200..299) c.inputStream else c.errorStream
            val page = stream?.use { it.readBytes() } ?: ByteArray(0)
            return parseSignIn(page.toString(Charsets.UTF_8))
        } finally {
            c.disconnect()
        }
    }

    private val sidRE = Regex(""""sid"\s*:\s*"([^"\\]+)"""")

    /**
     * The short form of the linkchain session of the credential (its claim
     * sid): "ses_" and the 8 characters after it, as the footer of the web
     * client shows it. It is the start of the sid in the logs of linkchain
     * ("credential renewed", sid=ses_...), so a person can find this phone
     * there. The credential is a JWS; the app reads its claims and does not
     * check the signature, because linkchain checks it at each exchange.
     * null: no credential, or no sid in it.
     */
    fun shortSession(credential: String?): String? {
        val claims = credential?.split('.')?.getOrNull(1)?.takeIf { it.isNotEmpty() } ?: return null
        val json = try { String(Base64.getUrlDecoder().decode(claims), Charsets.UTF_8) } catch (e: IllegalArgumentException) { return null }
        // The app has no JSON library; a sid has no escapes.
        return sidRE.find(json)?.groupValues?.get(1)?.take("ses_".length + 8)
    }

    /** The time to get a new token: at 2/3 of its life, as the web client and the CLI do. */
    fun nextExchange(nowMs: Long, expiresMs: Long): Long = nowMs + (expiresMs - nowMs) * 2 / 3

    /** A call renews the credential when the last renewal is more than 10 minutes old. */
    fun renewDue(nowMs: Long, renewedMs: Long): Boolean = nowMs - renewedMs > RENEW_EVERY_MS

    /**
     * linkchain refused the credential (expired, session ended, subject
     * stopped): the app signs out. A network error keeps the sign-in and
     * the old token for the next try.
     */
    fun signsOut(e: Exception): Boolean = e is RpcException && e.code in 400..499

    private fun client(url: String, bearer: String? = null) = HttpCarrier(url) { bearer }.linkchain

    /**
     * linkchain remembers the identity in the browser and goes straight to
     * LinkKeys. chooseIdentity makes it show its page with an empty
     * identity field, so that a person can sign in as someone else. The app
     * sends no credential_key: the credential comes in plain text, over TLS.
     */
    fun beginLogin(url: String, chooseIdentity: Boolean = false): BeginLoginResponse =
        client(url).beginLogin(BeginLoginRequest(client = "magi", returnUrl = MainActivity.RETURN_URL, chooseIdentity = if (chooseIdentity) true else null))

    /** Polls with the code of the return, keeps the credential, and gets the first token. */
    fun finishLogin(s: Settings, url: String, loginId: String, code: String?) {
        val r = client(url).pollLogin(PollLoginRequest(loginId = loginId, waitMs = 10_000UL, code = code))
        val credential = r.credential
        if (r.status != "complete" || credential == null) throw RpcException(0, "The sign in is ${r.status}.")
        s.clearToken()
        s.saveCredential(credential, url)
        r.subject?.takeIf { it.isNotEmpty() }?.let { s.identity = it.removePrefix("user:") }
        exchange(s)
    }

    /** Writes a failure of linkchain to the log of the phone. A test of the JVM has no android.util.Log. */
    @Volatile internal var warn: (String) -> Unit = { android.util.Log.w("MagiSignIn", it) }

    // The number of exchanges for the audience magi that this process
    // started. A call that waited for the exchange of another call takes
    // its result, also a failure: calls at the same time make one
    // exchange. All Settings objects of the process share this object and
    // its lock.
    @Volatile private var exchanges = 0L

    /**
     * The token for a call of Magi. With linkchain, it exchanges the
     * credential when the token is due, and it renews the credential after
     * 10 minutes. A failure keeps the old token: the call can still pass,
     * and a 401 tries once more (HttpCarrier, refused).
     */
    fun token(s: Settings): String? {
        if (s.credential == null) return s.token
        val seen = exchanges
        synchronized(this) {
            val now = s.now()
            try {
                if (exchanges == seen && (s.token == null || now >= s.tokenDueMs)) exchange(s)
                val credential = s.credential
                if (credential != null && renewDue(now, s.renewedMs)) renew(s, credential, now)
            } catch (e: Exception) {
                warn("linkchain: $e")
            }
        }
        return s.token
    }

    /** Gets a new token of the audience magi. A refusal of linkchain forgets the sign-in. */
    @Synchronized
    fun exchange(s: Settings, afterRefusal: Boolean = false) {
        val credential = s.credential ?: throw RpcException(401, "Sign in again.")
        val now = s.now()
        exchanges++
        try {
            val r = client(s.linkchainUrl).exchange(ExchangeRequest(subjectToken = credential, subjectTokenType = CREDENTIAL_TYPE, audience = "magi"))
            val expires = r.expiresMs.toLong()
            s.saveToken(r.token, r.subject, expires, nextExchange(now, expires), afterRefusal)
        } catch (e: Exception) {
            if (signsOut(e)) forget(s)
            throw e
        }
    }

    /**
     * Magi refused the token used (a 401). The app gets a new token only
     * when no other call got one, and only one time for each token: when
     * Magi also refuses the token of that exchange, a new exchange at each
     * call gives the same refusal. HttpCarrier tries the call again only
     * with a different token.
     */
    @Synchronized
    fun refused(s: Settings, used: String?) {
        if (s.token != used || s.tokenAfterRefusal) return
        exchange(s, afterRefusal = true)
    }

    // An exchange for the audience linkchain is a renewal: a new credential
    // of the same session. It moves the end of the session. The time of the
    // renewal is written before the exchange: when the answer does not come
    // (the network, a timeout), the next try is 10 minutes later, not at
    // the next call.
    private fun renew(s: Settings, credential: String, now: Long) {
        s.renewedMs = now
        try {
            val r = client(s.linkchainUrl).exchange(ExchangeRequest(subjectToken = credential, subjectTokenType = CREDENTIAL_TYPE, audience = "linkchain"))
            s.saveCredential(r.token, s.linkchainUrl)
        } catch (e: Exception) {
            if (signsOut(e)) forget(s)
            throw e
        }
    }

    private fun forget(s: Settings) {
        s.clearToken()
        s.signInEnded = true
    }

    /** Ends the session at linkchain, so that the credential works nowhere after it. Call it off the main thread. */
    fun endSession(url: String, credential: String) {
        client(url, credential).endSession(EndSessionRequest())
    }
}
