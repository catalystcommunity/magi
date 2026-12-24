package community.catalyst.magi

import android.media.AudioAttributes
import android.media.AudioFormat
import android.media.AudioTrack
import kotlin.math.PI
import kotlin.math.exp
import kotlin.math.ln
import kotlin.math.sin

/**
 * The short tones of a spoken turn (docs/speech-interaction.md, 4.4). They
 * differ from the closing tone and from the notice tone (Talk.kt).
 *
 *  - The acknowledgement tone ([play]): Magi accepted a typed message and
 *    builds the spoken reply. It is one short rising glide (880 to 1320
 *    Hz), the same as the web client.
 *  - The "heard" sound ([heard]): the phone has the whole spoken turn and
 *    sends it. It is the same glide, quieter.
 *  - The "listening" sound ([listening]): the phone heard a name, or live
 *    talk or the assistant gesture opened a conversation. It is two quick
 *    rising notes (660 Hz, then 990 Hz).
 *
 * The two sounds of a spoken turn are quiet and at most [SOUND_MS] long:
 * they do not disturb other people, and the speech detector does not take
 * them for speech (Ear.hush).
 */
object Ack {
    internal const val RATE = 24_000
    /** The longest sound of a spoken turn. */
    const val SOUND_MS = 100
    private const val QUIET = 0.2

    /** A note: frequency from [from] to [to] in [glideMs], a rise in [attackMs], and a decay with the time constant [decayMs]. */
    private class Note(val startMs: Int, val ms: Int, val from: Double, val to: Double, val glideMs: Int, val attackMs: Int, val decayMs: Int)

    private fun pcm(ms: Int, gain: Double, vararg notes: Note): ShortArray {
        val out = ShortArray(RATE * ms / 1000)
        for (n in notes) {
            val first = RATE * n.startMs / 1000
            val count = RATE * n.ms / 1000
            val glide = n.glideMs / 1000.0
            val attack = n.attackMs / 1000.0
            val len = n.ms / 1000.0
            var phase = 0.0
            for (i in 0 until count) {
                val t = i.toDouble() / RATE
                val f = if (t < glide) n.from * exp(ln(n.to / n.from) * t / glide) else n.to
                phase += 2 * PI * f / RATE
                // The fade of the last 3 ms: a note that ends does not click.
                val env = (t / attack).coerceAtMost(1.0) * exp(-(t - attack).coerceAtLeast(0.0) * 1000 / n.decayMs) * ((len - t) / 0.003).coerceAtMost(1.0)
                out[first + i] = (sin(phase) * env * gain * Short.MAX_VALUE).toInt().toShort()
            }
        }
        return out
    }

    private val glide = Note(0, SOUND_MS, 880.0, 1320.0, glideMs = 70, attackMs = 8, decayMs = 16)
    private val ackPcm: ShortArray by lazy { pcm(SOUND_MS, 0.35, glide) }
    internal val heardPcm: ShortArray by lazy { pcm(SOUND_MS, QUIET, glide) }
    internal val listeningPcm: ShortArray by lazy {
        pcm(90, QUIET,
            Note(0, 40, 660.0, 660.0, glideMs = 0, attackMs = 4, decayMs = 14),
            Note(50, 40, 990.0, 990.0, glideMs = 0, attackMs = 4, decayMs = 14))
    }

    /** Plays the acknowledgement tone; [call] uses the voice call path of hands-free talk. */
    fun play(call: Boolean) { play(ackPcm, call) }

    /** Plays the "heard" sound: the phone sends the spoken turn. */
    fun heard(call: Boolean) { play(heardPcm, call) }

    /** Plays the "listening" sound: Magi listens now. */
    fun listening(call: Boolean) { play(listeningPcm, call) }

    private fun play(pcm: ShortArray, call: Boolean) {
        runCatching {
            val usage = if (call) AudioAttributes.USAGE_VOICE_COMMUNICATION else AudioAttributes.USAGE_ASSISTANT
            val track = AudioTrack.Builder()
                .setAudioAttributes(AudioAttributes.Builder().setUsage(usage).setContentType(AudioAttributes.CONTENT_TYPE_SONIFICATION).build())
                .setAudioFormat(AudioFormat.Builder().setEncoding(AudioFormat.ENCODING_PCM_16BIT).setSampleRate(RATE).setChannelMask(AudioFormat.CHANNEL_OUT_MONO).build())
                .setTransferMode(AudioTrack.MODE_STATIC)
                .setBufferSizeInBytes(pcm.size * 2)
                .build()
            track.write(pcm, 0, pcm.size)
            track.setNotificationMarkerPosition(pcm.size)
            track.setPlaybackPositionUpdateListener(object : AudioTrack.OnPlaybackPositionUpdateListener {
                override fun onMarkerReached(t: AudioTrack) { t.release() }
                override fun onPeriodicNotification(t: AudioTrack) {}
            })
            track.play()
        }
    }
}
