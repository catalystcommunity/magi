package community.catalyst.magi

import community.catalyst.magi.client.linkchain.BeginLoginResponse
import community.catalyst.magi.client.linkchain.EndSessionResponse
import community.catalyst.magi.client.linkchain.beginLoginRequestFromCbor
import community.catalyst.magi.client.linkchain.toCbor as linkchainCbor
import community.catalyst.magi.client.magi.Message
import community.catalyst.magi.client.magi.SayRequest
import community.catalyst.magi.client.magi.SayResponse
import community.catalyst.magi.client.magi.sayRequestFromCbor
import community.catalyst.magi.client.magi.toCbor
import java.io.BufferedInputStream
import java.io.IOException
import java.net.InetAddress
import java.net.ServerSocket
import kotlin.test.AfterTest
import kotlin.test.BeforeTest
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertFailsWith
import kotlin.test.assertNull

/** A one-thread HTTP/1.1 server: enough for the carrier, without com.sun.net.httpserver. LinkchainTest uses it too. */
internal class FakeServer(val handle: (path: String, headers: Map<String, String>, body: ByteArray) -> Triple<Int, String, ByteArray>) {
    val socket = ServerSocket(0, 10, InetAddress.getByName("127.0.0.1"))
    private val thread = Thread {
        while (!socket.isClosed) {
            val s = try { socket.accept() } catch (_: Exception) { return@Thread }
            s.use {
                val input = BufferedInputStream(it.getInputStream())
                fun line(): String {
                    val b = StringBuilder()
                    while (true) {
                        val c = input.read()
                        if (c < 0 || c == '\n'.code) return b.toString().trimEnd('\r')
                        b.append(c.toChar())
                    }
                }
                val path = line().split(" ")[1]
                val headers = generateSequence { line().takeIf { l -> l.isNotEmpty() } }
                    .associate { l -> l.substringBefore(":").lowercase() to l.substringAfter(":").trim() }
                val body = input.readNBytes(headers["content-length"]?.toInt() ?: 0)
                val (status, type, out) = handle(path, headers, body)
                val w = it.getOutputStream()
                w.write("HTTP/1.1 $status X\r\nContent-Type: $type\r\nContent-Length: ${out.size}\r\nConnection: close\r\n\r\n".toByteArray())
                w.write(out)
                w.flush()
            }
        }
    }.apply { isDaemon = true; start() }

    val port get() = socket.localPort
    fun close() = socket.close()
}

class RpcTest {
    private lateinit var server: FakeServer
    private var seenAuth: String? = null
    private var seenAgent: String? = null

    @BeforeTest
    fun start() {
        server = FakeServer { path, headers, body ->
            when (path) {
                "/rpc/MagiService/say" -> {
                    seenAuth = headers["authorization"]
                    seenAgent = headers["user-agent"]
                    val req = sayRequestFromCbor(body)
                    val out = SayResponse(
                        message = Message(
                            id = "m1", stream = "str_1", persona = req.persona ?: "persona:magi", seq = 7UL, author = "user:x@example.local",
                            authorKind = "human", modality = if (req.audio != null) "voice" else "text", text = req.text ?: "",
                            refs = emptyList(), links = emptyList(), visibility = "private", visibilityBy = "", createdMs = 1UL,
                        ),
                    ).toCbor()
                    Triple(200, "application/cbor", out)
                }
                else -> Triple(401, "application/json", """{"code":401,"message":"token \"expired\""}""".toByteArray())
            }
        }
    }

    @AfterTest
    fun stop() = server.close()

    private fun base() = "http://127.0.0.1:${server.port}"

    @Test
    fun callRoundTripsThroughTheGeneratedCodec() {
        val c = HttpCarrier(base()) { "tok" }
        val r = c.magi.say(SayRequest(text = "hello", audio = byteArrayOf(1, 2, 3), audioType = "audio/ogg"))
        assertEquals("str_1", r.message.stream)
        assertEquals("persona:magi", r.message.persona)
        assertEquals("hello", r.message.text)
        assertEquals("voice", r.message.modality)
        assertEquals(7UL, r.message.seq)
        assertEquals("Bearer tok", seenAuth)
        assertEquals("magi-android/1", seenAgent)
    }

    @Test
    fun errorsCarryTheRpcCode() {
        val c = HttpCarrier(base()) { null }
        val e = assertFailsWith<RpcException> {
            c.magi.read(community.catalyst.magi.client.magi.ReadRequest(persona = "persona:magi"))
        }
        assertEquals(401, e.code)
        assertEquals("token \"expired\"", e.message)
    }

    @Test
    fun parseErrorFallsBackToTheBody() {
        assertEquals(502 to "error code: 1010", HttpCarrier.parseError(502, "error code: 1010\n"))
        assertEquals(400 to "bad", HttpCarrier.parseError(500, """{"code": 400, "message": "bad"}"""))
    }

    /** A server that takes only the token "new" for say. */
    private fun newTokenServer() = FakeServer { path, headers, _ ->
        if (path == "/rpc/MagiService/say" && headers["authorization"] == "Bearer new") {
            val out = SayResponse(
                message = Message(
                    id = "m2", stream = "str_1", persona = "persona:magi", seq = 8UL, author = "user:x@example.local",
                    authorKind = "human", modality = "text", text = "hello", refs = emptyList(), links = emptyList(),
                    visibility = "private", visibilityBy = "", createdMs = 1UL,
                ),
            ).toCbor()
            Triple(200, "application/cbor", out)
        } else Triple(401, "application/json", """{"code":401,"message":"token expired"}""".toByteArray())
    }

    @Test
    fun a401GetsOneNewTokenAndOneMoreTry() {
        val s = newTokenServer()
        try {
            var token = "old"
            var exchanges = 0
            val c = HttpCarrier("http://127.0.0.1:${s.port}", newToken = { exchanges++; token = "new" }) { token }
            assertEquals("m2", c.magi.say(SayRequest(text = "hello")).message.id)
            assertEquals(1, exchanges)
        } finally {
            s.close()
        }
    }

    @Test
    fun a401AfterTheNewTokenSignsOut() {
        val s = newTokenServer()
        try {
            var exchanges = 0
            val c = HttpCarrier("http://127.0.0.1:${s.port}", newToken = { exchanges++ }) { "old" }
            val e = assertFailsWith<RpcException> { c.magi.say(SayRequest(text = "hello")) }
            assertEquals(401, e.code)
            assertEquals("token expired", e.message)
            assertEquals(1, exchanges)
        } finally {
            s.close()
        }
    }

    @Test
    fun aRefusedCredentialGivesThe401OfMagi() {
        val s = newTokenServer()
        try {
            val c = HttpCarrier("http://127.0.0.1:${s.port}", newToken = { throw RpcException(400, "session ended") }) { "old" }
            val e = assertFailsWith<RpcException> { c.magi.say(SayRequest(text = "hello")) }
            assertEquals(401, e.code)
            assertEquals("token expired", e.message)
        } finally {
            s.close()
        }
    }

    @Test
    fun aNetworkErrorAtTheExchangeKeepsTheSignIn() {
        val s = newTokenServer()
        try {
            val c = HttpCarrier("http://127.0.0.1:${s.port}", newToken = { throw IOException("linkchain unreachable") }) { "old" }
            val e = assertFailsWith<IOException> { c.magi.say(SayRequest(text = "hello")) }
            assertFalse(e is RpcException)
            assertEquals("linkchain unreachable", e.message)
        } finally {
            s.close()
        }
    }

    @Test
    fun identityServiceCallsGetNoNewToken() {
        var exchanges = 0
        val c = HttpCarrier(base(), newToken = { exchanges++ }) { "old" }
        val e = assertFailsWith<RpcException> { c.identity.refresh(community.catalyst.magi.client.identity.RefreshRequest()) }
        assertEquals(401, e.code)
        assertEquals(0, exchanges)
    }

    @Test
    fun beginLoginGoesToLinkchainWithTheReturnUrl() {
        var seenPath: String? = null
        var seen: community.catalyst.magi.client.linkchain.BeginLoginRequest? = null
        val s = FakeServer { path, _, body ->
            seenPath = path
            seen = beginLoginRequestFromCbor(body)
            Triple(200, "application/cbor", BeginLoginResponse(loginId = "lg_1", url = "https://linkchain.example.local/login/lg_1", expiresMs = 99UL).linkchainCbor())
        }
        try {
            val b = Linkchain.beginLogin("http://127.0.0.1:${s.port}/")
            assertEquals("lg_1", b.loginId)
            assertEquals("https://linkchain.example.local/login/lg_1", b.url)
            assertEquals(99UL, b.expiresMs)
            assertEquals("/rpc/TokenService/begin-login", seenPath)
            assertEquals("magi", seen?.client)
            assertEquals("community.catalyst.magi:/signed-in", seen?.returnUrl)
            assertNull(seen?.identityHint)
            // The main sign-in lets linkchain use the identity that it remembers.
            assertNull(seen?.chooseIdentity)
            assertNull(seen?.credentialKey)
        } finally {
            s.close()
        }
    }

    @Test
    fun signInAsSomeoneElseSendsChooseIdentity() {
        var seen: community.catalyst.magi.client.linkchain.BeginLoginRequest? = null
        val s = FakeServer { _, _, body ->
            seen = beginLoginRequestFromCbor(body)
            Triple(200, "application/cbor", BeginLoginResponse(loginId = "lg_2", url = "https://linkchain.example.local/login/lg_2", expiresMs = 99UL).linkchainCbor())
        }
        try {
            assertEquals("lg_2", Linkchain.beginLogin("http://127.0.0.1:${s.port}", chooseIdentity = true).loginId)
            assertEquals(true, seen?.chooseIdentity)
            assertEquals("magi", seen?.client)
            assertEquals("community.catalyst.magi:/signed-in", seen?.returnUrl)
            assertNull(seen?.identityHint)
        } finally {
            s.close()
        }
    }

    @Test
    fun endSessionSendsTheCredential() {
        var seenPath: String? = null
        var seenBearer: String? = null
        val s = FakeServer { path, headers, _ ->
            seenPath = path
            seenBearer = headers["authorization"]
            Triple(200, "application/cbor", EndSessionResponse().linkchainCbor())
        }
        try {
            Linkchain.endSession("http://127.0.0.1:${s.port}", "cred_1")
            assertEquals("/rpc/TokenService/end-session", seenPath)
            assertEquals("Bearer cred_1", seenBearer)
        } finally {
            s.close()
        }
    }
}
