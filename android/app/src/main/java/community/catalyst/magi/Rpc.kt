package community.catalyst.magi

import community.catalyst.magi.client.identity.IdentityClient
import community.catalyst.magi.client.linkchain.TokenClient
import community.catalyst.magi.client.magi.MagiClient
import java.io.IOException
import java.net.HttpURLConnection
import java.net.URL

/** An error that the server returned: an RPC code (HTTP status) and a message. */
class RpcException(val code: Int, message: String) : IOException(message)

/**
 * Carrier for the generated clients. A call is POST {base}/rpc/{service}/{op}
 * with a CBOR body and the bearer token. An error is a non-2xx status with a
 * JSON body {"code": int, "message": str}. newToken gets a new token after a
 * 401 for the token that Magi refused (with linkchain), or throws.
 */
class HttpCarrier(base: String, private val newToken: ((refused: String?) -> Unit)? = null, private val token: () -> String?) {
    private val base = base.trimEnd('/')

    /** A carrier of Magi with the token of the sign-in: with linkchain, a token by exchange. */
    constructor(settings: Settings) : this(settings.server, { Linkchain.refused(settings, it) }, { Linkchain.token(settings) })

    fun call(service: String, op: String, body: ByteArray): ByteArray {
        val used = token()
        try {
            return send(service, op, body, used)
        } catch (e: RpcException) {
            // Magi refused the token, for example after it expired in a sleep
            // of the phone: one new token, and one more try.
            val renew = newToken
            if (e.code != 401 || renew == null || service == "IdentityService") throw e
            try {
                renew(used)
            } catch (x: Exception) {
                // linkchain refused the credential: the 401 signs out. A
                // network error keeps the sign-in for the next call.
                throw if (Linkchain.signsOut(x)) e else x
            }
            // No new token: Magi refused the token of the exchange after a
            // 401 already, and the same token gets the same answer.
            val next = token()
            if (next == used) throw e
            return send(service, op, body, next)
        }
    }

    private fun send(service: String, op: String, body: ByteArray, bearer: String?): ByteArray {
        val c = URL("$base/rpc/$service/$op").openConnection() as HttpURLConnection
        try {
            c.requestMethod = "POST"
            c.doOutput = true
            c.connectTimeout = 15_000
            c.readTimeout = 120_000 // long polls wait up to 30 s; a reply can take longer
            c.setRequestProperty("Content-Type", "application/cbor")
            c.setRequestProperty("User-Agent", "magi-android/1")
            bearer?.let { c.setRequestProperty("Authorization", "Bearer $it") }
            c.outputStream.use { it.write(body) }
            val status = c.responseCode
            if (status in 200..299) return c.inputStream.use { it.readBytes() }
            val text = (c.errorStream?.use { it.readBytes() } ?: ByteArray(0)).toString(Charsets.UTF_8)
            val (code, message) = parseError(status, text)
            throw RpcException(code, message.ifEmpty { "HTTP $status" })
        } finally {
            c.disconnect()
        }
    }

    companion object {
        private val codeRE = Regex(""""code"\s*:\s*(\d+)""")
        private val messageRE = Regex(""""message"\s*:\s*"((?:[^"\\]|\\.)*)"""")

        /** Reads {"code", "message"} without a JSON library; other bodies become the message. */
        fun parseError(status: Int, body: String): Pair<Int, String> {
            val code = codeRE.find(body)?.groupValues?.get(1)?.toIntOrNull()
            val message = messageRE.find(body)?.groupValues?.get(1)
                ?.replace("""\"""", "\"")?.replace("""\\""", "\\")
            return if (code == null && message == null) status to body.trim().take(300) else (code ?: status) to (message ?: "")
        }
    }

    val identity = IdentityClient(object : community.catalyst.magi.client.identity.Transport {
        override fun call(service: String, op: String, request: ByteArray) = this@HttpCarrier.call(service, op, request)
    })

    val linkchain = TokenClient(object : community.catalyst.magi.client.linkchain.Transport {
        override fun call(service: String, op: String, request: ByteArray) = this@HttpCarrier.call(service, op, request)
    })

    val magi = MagiClient(object : community.catalyst.magi.client.magi.Transport {
        override fun call(service: String, op: String, request: ByteArray) = this@HttpCarrier.call(service, op, request)
    })
}
