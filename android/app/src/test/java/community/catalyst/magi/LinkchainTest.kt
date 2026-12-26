package community.catalyst.magi

import android.content.SharedPreferences
import community.catalyst.magi.client.linkchain.ExchangeResponse
import community.catalyst.magi.client.linkchain.exchangeRequestFromCbor
import community.catalyst.magi.client.linkchain.toCbor
import community.catalyst.magi.client.magi.ReportDeliveryRequest
import community.catalyst.magi.client.magi.ReportDeliveryResponse
import community.catalyst.magi.client.magi.toCbor as magiCbor
import java.io.IOException
import java.lang.reflect.InvocationHandler
import java.lang.reflect.Proxy
import java.net.UnknownHostException
import java.util.Base64
import java.util.Collections
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.atomic.AtomicInteger
import java.util.concurrent.atomic.AtomicLong
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertIs
import kotlin.test.assertTrue

class LinkchainTest {
    /**
     * Preferences in memory, as the SharedPreferences of one process: all
     * Settings objects share one map, and an edit shows at apply or commit.
     */
    private class Prefs {
        val values: MutableMap<String, Any?> = Collections.synchronizedMap(HashMap())
        val prefs: SharedPreferences = Proxy.newProxyInstance(javaClass.classLoader, arrayOf(SharedPreferences::class.java),
            InvocationHandler { _, m, args ->
                when (m.name) {
                    "edit" -> editor()
                    "contains" -> values.containsKey(args!![0] as String)
                    "getAll" -> synchronized(values) { HashMap(values) }
                    "registerOnSharedPreferenceChangeListener", "unregisterOnSharedPreferenceChangeListener" -> null
                    else -> synchronized(values) { val k = args!![0] as String; if (values.containsKey(k)) values[k] else args[1] }
                }
            }) as SharedPreferences

        private fun editor(): SharedPreferences.Editor {
            val puts = HashMap<String, Any?>()
            val removes = HashSet<String>()
            return Proxy.newProxyInstance(javaClass.classLoader, arrayOf(SharedPreferences.Editor::class.java),
                InvocationHandler { proxy, m, args ->
                    when (m.name) {
                        "remove" -> { removes.add(args!![0] as String); proxy }
                        "clear" -> throw UnsupportedOperationException("clear")
                        "apply", "commit" -> {
                            synchronized(values) {
                                removes.forEach { values.remove(it) }
                                values.putAll(puts)
                            }
                            if (m.name == "commit") true else null
                        }
                        else -> { puts[args!![0] as String] = args[1]; proxy }
                    }
                }) as SharedPreferences.Editor
        }
    }

    /**
     * linkchain at the fake clock: an exchange for the audience magi gives a
     * token of 1 hour, a renewal gives a credential of 24 hours. loseRenewals:
     * linkchain renews, but the answer does not come to the app (a 502 of a
     * proxy).
     */
    private class FakeLinkchain(val clock: AtomicLong, val loseRenewals: Boolean = false) {
        /** The times of the exchanges for the audience magi, and of the renewals. */
        val exchanges = CopyOnWriteArrayList<Long>()
        val renewals = CopyOnWriteArrayList<Long>()
        val server = FakeServer { path, _, body ->
            val now = clock.get()
            val audience = if (path == "/rpc/TokenService/exchange") runCatching { exchangeRequestFromCbor(body).audience }.getOrNull() else null
            when {
                audience == "magi" -> {
                    exchanges.add(now)
                    val r = ExchangeResponse(token = "magi-${exchanges.size}", audience = "magi", subject = "user:x@example.local",
                        scope = listOf("magi"), expiresMs = (now + 3600_000L).toULong())
                    Triple(200, "application/cbor", r.toCbor())
                }
                audience == "linkchain" -> {
                    renewals.add(now)
                    if (loseRenewals) Triple(502, "text/plain", "bad gateway".toByteArray())
                    else Triple(200, "application/cbor", ExchangeResponse(token = "cred-${renewals.size}", audience = "linkchain",
                        subject = "user:x@example.local", scope = emptyList(), expiresMs = (now + 24 * 3600_000L).toULong()).toCbor())
                }
                else -> Triple(404, "application/json", """{"code":404,"message":"no such call"}""".toByteArray())
            }
        }
        val url get() = "http://127.0.0.1:${server.port}"
    }

    private val t0 = 1_700_000_000_000L

    /** The state after the sign-in: a credential of the time t0 and no token. */
    private fun signedIn(clock: AtomicLong, linkchainUrl: String, server: String = "https://magi.example.local"): Prefs {
        val p = Prefs()
        val s = Settings(p.prefs) { clock.get() }
        s.server = server
        s.saveCredential("cred-0", linkchainUrl)
        return p
    }

    /** Runs call on n threads at the same time, each with its own Settings, and waits for them. */
    private fun atOnce(n: Int, p: Prefs, clock: AtomicLong, call: (Settings) -> Unit) {
        val threads = (1..n).map { Thread { call(Settings(p.prefs) { clock.get() }) } }
        threads.forEach { it.start() }
        threads.forEach { it.join() }
    }

    // As magi/web/web.go writes the page.
    private fun page(json: String) = "<html><head><title>Magi</title><script id=\"magi-signin\" type=\"application/json\">$json</script>\n</head><body></body></html>"

    @Test
    fun theElementGivesTheLinkchainUrl() {
        assertEquals(
            "https://linkchain.example.local",
            Linkchain.parseSignIn(page("""{"linkchain_url":"https://linkchain.example.local"}""")),
        )
        assertEquals(
            "https://linkchain.example.local/a?b=1&c=2",
            Linkchain.parseSignIn(page("""{"linkchain_url":"https://linkchain.example.local/a?b=1&c=2/"}""")),
        )
        // Go escapes "&" in JSON (web.go).
        assertEquals(
            "https://linkchain.example.local/a?b=1&c=2",
            Linkchain.parseSignIn(page("""{"linkchain_url":"https://linkchain.example.local/a?b=1\u0026c=2"}""")),
        )
    }

    @Test
    fun noElementOrNoUrlIsNoSignIn() {
        assertEquals(null, Linkchain.parseSignIn("<html><head></head></html>"))
        assertEquals(null, Linkchain.parseSignIn(""))
        assertEquals(null, Linkchain.parseSignIn(page("""{}""")))
        assertEquals(null, Linkchain.parseSignIn(page("""{"linkchain_url":""}""")))
        assertEquals(null, Linkchain.parseSignIn(page("not json")))
    }

    /** A credential in the form of linkchain (a JWS) with the claims json. */
    private fun jws(json: String): String {
        val enc = Base64.getUrlEncoder().withoutPadding()
        return enc.encodeToString("""{"alg":"ML-DSA-44","typ":"at+jwt"}""".toByteArray()) + "." + enc.encodeToString(json.toByteArray()) + ".c2ln"
    }

    @Test
    fun theShortSessionIsSesAndTheEightCharactersAfterIt() {
        val claims = """{"iss":"https://linkchain.example.local","sub":"user:ada@example.local","aud":"linkchain","name":"Ådå","sid":"SID"}"""
        assertEquals("ses_MiTIExm9", Linkchain.shortSession(jws(claims.replace("SID", "ses_MiTIExm9zQ4fVb"))))
        // At the length of the short form, and one character past it.
        assertEquals("ses_MiTIExm9", Linkchain.shortSession(jws(claims.replace("SID", "ses_MiTIExm9"))))
        assertEquals("ses_MiTIExm9", Linkchain.shortSession(jws(claims.replace("SID", "ses_MiTIExm9z"))))
        // A space after the colon is also JSON.
        assertEquals("ses_MiTIExm9", Linkchain.shortSession(jws("""{"sub":"user:ada@example.local", "sid" : "ses_MiTIExm9zQ4fVb"}""")))
    }

    @Test
    fun noCredentialOrNoSidIsNoSession() {
        assertEquals(null, Linkchain.shortSession(null))
        assertEquals(null, Linkchain.shortSession(""))
        // The credentials of the other tests are not a JWS.
        assertEquals(null, Linkchain.shortSession("cred-0"))
        assertEquals(null, Linkchain.shortSession(jws("""{"sub":"service:coding-eval","aud":"linkchain"}""")))
        assertEquals(null, Linkchain.shortSession(jws("""{"sub":"user:ada@example.local","sid":""}""")))
        assertEquals(null, Linkchain.shortSession("a.!!!.b"))
    }

    @Test
    fun theNextExchangeIsAtTwoThirdsOfTheLife() {
        val now = 1_700_000_000_000L
        assertEquals(now + 40 * 60_000L, Linkchain.nextExchange(now, now + 3600_000L))
        assertEquals(now + 2_000L, Linkchain.nextExchange(now, now + 3_000L))
        // An expired token is due at once.
        assertEquals(now - 2_000L, Linkchain.nextExchange(now, now - 3_000L))
    }

    @Test
    fun aCallRenewsTheCredentialAfterTenMinutes() {
        val now = 1_700_000_000_000L
        assertFalse(Linkchain.renewDue(now, now))
        assertFalse(Linkchain.renewDue(now, now - 10 * 60_000L))
        assertTrue(Linkchain.renewDue(now, now - 10 * 60_000L - 1))
        // A credential of before this app (no renewal yet) renews at the first call.
        assertTrue(Linkchain.renewDue(now, 0))
    }

    @Test
    fun aRefusalOfLinkchainSignsOutAndANetworkErrorDoesNot() {
        assertTrue(Linkchain.signsOut(RpcException(400, "credential expired")))
        assertTrue(Linkchain.signsOut(RpcException(401, "session ended")))
        assertTrue(Linkchain.signsOut(RpcException(403, "subject stopped")))
        assertTrue(Linkchain.signsOut(RpcException(499, "x")))
        assertFalse(Linkchain.signsOut(RpcException(500, "internal")))
        assertFalse(Linkchain.signsOut(RpcException(502, "bad gateway")))
        assertFalse(Linkchain.signsOut(RpcException(0, "The sign in is failed.")))
        assertFalse(Linkchain.signsOut(IOException("connection reset")))
        assertFalse(Linkchain.signsOut(UnknownHostException("linkchain.example.local")))
    }

    @Test
    fun callsOfManySettingsAndThreadsShareOneExchangeAndRenewEveryTenMinutes() {
        val clock = AtomicLong(t0)
        val lc = FakeLinkchain(clock)
        try {
            val p = signedIn(clock, lc.url)
            val noToken = AtomicInteger()
            // Two hours of calls: each 5 seconds, 8 threads at the same time.
            for (t in 0L until 2 * 3600_000L step 5_000L) {
                clock.set(t0 + t)
                atOnce(8, p, clock) { s -> if (Linkchain.token(s) == null) noToken.incrementAndGet() }
            }
            assertEquals(0, noToken.get())
            // The token lives 1 hour: the next exchange is at 2/3 of its life, 40 minutes.
            assertEquals(listOf(t0, t0 + 40 * 60_000L, t0 + 80 * 60_000L), lc.exchanges.toList())
            // A renewal is due more than 10 minutes after the one before:
            // not at 600 s, at the first call after it (605 s).
            assertEquals((1..11).map { t0 + it * 605_000L }, lc.renewals.toList())
            val s = Settings(p.prefs) { clock.get() }
            assertEquals("magi-3", s.token)
            assertEquals("cred-11", s.credential)
            assertEquals(t0 + 11 * 605_000L, s.renewedMs)
        } finally {
            lc.server.close()
        }
    }

    @Test
    fun aRenewalWithNoAnswerWaitsTenMinutesForTheNextTry() {
        val clock = AtomicLong(t0)
        val lc = FakeLinkchain(clock, loseRenewals = true)
        val warnings = CopyOnWriteArrayList<String>()
        val warn = Linkchain.warn
        Linkchain.warn = { warnings.add(it) }
        try {
            val p = signedIn(clock, lc.url)
            for (t in 0L until 30 * 60_000L step 5_000L) {
                clock.set(t0 + t)
                atOnce(4, p, clock) { s -> Linkchain.token(s) }
            }
            assertEquals(listOf(t0 + 605_000L, t0 + 1_210_000L), lc.renewals.toList())
            assertEquals(listOf(t0), lc.exchanges.toList())
            assertEquals(2, warnings.size)
            warnings.forEach { assertTrue(it.contains("bad gateway"), it) }
            // A 5xx keeps the sign-in and the old credential.
            val s = Settings(p.prefs) { clock.get() }
            assertEquals("cred-0", s.credential)
            assertEquals("magi-1", s.token)
        } finally {
            Linkchain.warn = warn
            lc.server.close()
        }
    }

    @Test
    fun aMagiThatRefusesEachTokenGetsOneExchangeAndTheCallsFail() {
        val clock = AtomicLong(t0)
        val lc = FakeLinkchain(clock)
        val magiCalls = AtomicInteger()
        val magi = FakeServer { _, _, _ ->
            magiCalls.incrementAndGet()
            Triple(401, "application/json", """{"code":401,"message":"token refused"}""".toByteArray())
        }
        try {
            val p = signedIn(clock, lc.url, "http://127.0.0.1:${magi.port}")
            // A token of before, 1 hour long: no exchange is due.
            Settings(p.prefs) { clock.get() }.saveToken("magi-0", "user:x@example.local", t0 + 3600_000L, t0 + 2400_000L)
            clock.set(t0 + 1_000L)
            val first = runCatching { HttpCarrier(Settings(p.prefs) { clock.get() }).magi.reportDelivery(ReportDeliveryRequest(message = "m1")) }
            val e = assertIs<RpcException>(first.exceptionOrNull())
            assertEquals(401, e.code)
            assertEquals("token refused", e.message)
            // One exchange, and one more try with its token.
            assertEquals(listOf(t0 + 1_000L), lc.exchanges.toList())
            assertEquals(2, magiCalls.get())

            // Magi refuses the new token too: the calls after it fail with no exchange.
            val failures = CopyOnWriteArrayList<Throwable>()
            for (round in 2..6) {
                clock.set(t0 + round * 1_000L)
                atOnce(4, p, clock) { s ->
                    runCatching { HttpCarrier(s).magi.reportDelivery(ReportDeliveryRequest(message = "m1")) }.exceptionOrNull()?.let { failures.add(it) }
                }
            }
            assertEquals(20, failures.size)
            failures.forEach {
                val x = assertIs<RpcException>(it)
                assertEquals(401, x.code)
                assertEquals("token refused", x.message)
            }
            assertEquals(listOf(t0 + 1_000L), lc.exchanges.toList())
            assertEquals(2 + 20, magiCalls.get())
            // The 401 does not sign out by itself: the app keeps the credential.
            assertEquals("cred-0", Settings(p.prefs) { clock.get() }.credential)
        } finally {
            magi.close()
            lc.server.close()
        }
    }

    @Test
    fun callsThatGetA401AtTheSameTimeShareOneExchange() {
        val clock = AtomicLong(t0)
        val lc = FakeLinkchain(clock)
        // Magi takes only the token of the first exchange.
        val magi = FakeServer { _, headers, _ ->
            if (headers["authorization"] == "Bearer magi-1") Triple(200, "application/cbor", ReportDeliveryResponse().magiCbor())
            else Triple(401, "application/json", """{"code":401,"message":"token expired"}""".toByteArray())
        }
        try {
            val p = signedIn(clock, lc.url, "http://127.0.0.1:${magi.port}")
            Settings(p.prefs) { clock.get() }.saveToken("magi-0", "user:x@example.local", t0 + 3600_000L, t0 + 2400_000L)
            val failures = CopyOnWriteArrayList<Throwable>()
            atOnce(8, p, clock) { s ->
                runCatching { HttpCarrier(s).magi.reportDelivery(ReportDeliveryRequest(message = "m1")) }.exceptionOrNull()?.let { failures.add(it) }
            }
            assertEquals(emptyList<Throwable>(), failures.toList())
            assertEquals(listOf(t0), lc.exchanges.toList())
            assertEquals("magi-1", Settings(p.prefs) { clock.get() }.token)
        } finally {
            magi.close()
            lc.server.close()
        }
    }
}
