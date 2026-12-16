package community.catalyst.magi

import java.io.IOException
import java.net.UnknownHostException
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertTrue

class LinkchainTest {
    // As magi/web/web.go writes the page.
    private fun page(json: String) = "<html><head><title>Magi</title><script id=\"magi-signin\" type=\"application/json\">$json</script>\n</head><body></body></html>"

    @Test
    fun theElementGivesTheSignIn() {
        assertEquals(
            SignIn("linkchain", "https://linkchain.example.local"),
            Linkchain.parseSignIn(page("""{"signin":"linkchain","linkchain_url":"https://linkchain.example.local"}""")),
        )
        assertEquals(
            SignIn("linkchain", "https://linkchain.example.local/a?b=1&c=2"),
            Linkchain.parseSignIn(page("""{"signin":"linkchain","linkchain_url":"https://linkchain.example.local/a?b=1&c=2/"}""")),
        )
        assertEquals(SignIn("identity"), Linkchain.parseSignIn(page("""{"signin":"identity"}""")))
    }

    @Test
    fun noElementOrNoUrlIsTheIdentitySignIn() {
        assertEquals(SignIn("identity"), Linkchain.parseSignIn("<html><head></head></html>"))
        assertEquals(SignIn("identity"), Linkchain.parseSignIn(""))
        assertEquals(SignIn("identity"), Linkchain.parseSignIn(page("""{"signin":"linkchain"}""")))
        assertEquals(SignIn("identity"), Linkchain.parseSignIn(page("""{"signin":"linkchain","linkchain_url":""}""")))
        assertEquals(SignIn("identity"), Linkchain.parseSignIn(page("not json")))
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
}
