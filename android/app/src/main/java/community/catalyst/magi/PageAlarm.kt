package community.catalyst.magi

import android.app.NotificationManager
import android.content.Context
import android.media.AudioAttributes
import android.media.AudioFormat
import android.media.AudioManager
import android.media.AudioTrack
import android.os.Handler
import android.os.Looper
import android.util.Log
import kotlin.math.PI
import kotlin.math.sin

/**
 * The sound of a page as samples. The app makes the sound: a sound file
 * of the phone can be absent or silent, and a page must not depend on it.
 */
object PageSound {
    const val RATE = 22050
    private const val BEEP_MS = 160
    private const val GAP_MS = 60
    private const val REST_MS = 700
    private const val RAMP_MS = 5
    private val tones = doubleArrayOf(1175.0, 1568.0, 1175.0, 1568.0)

    /**
     * One round of the alarm: four beeps of two tones, then a rest. The
     * round starts and ends at zero, so a loop of it has no click.
     */
    fun pcm(): ShortArray {
        val beep = RATE * BEEP_MS / 1000
        val gap = RATE * GAP_MS / 1000
        val ramp = RATE * RAMP_MS / 1000
        val out = ShortArray(tones.size * (beep + gap) + RATE * REST_MS / 1000)
        var at = 0
        for (hz in tones) {
            for (i in 0 until beep) {
                val t = i.toDouble() / RATE
                // The third harmonic makes the top of the wave flat: more
                // sound at the same peak. 0.92 is the peak of the sum.
                val v = (sin(2 * PI * hz * t) + 0.3 * sin(2 * PI * 3 * hz * t)) / 0.92
                val edge = minOf(1.0, i.toDouble() / ramp, (beep - 1 - i).toDouble() / ramp)
                out[at + i] = (v.coerceIn(-1.0, 1.0) * edge * 0.95 * Short.MAX_VALUE).toInt().toShort()
            }
            at += beep + gap
        }
        return out
    }

    /** The lowest alarm volume of a page for a phone with the highest volume max: 70 %. */
    fun floor(max: Int): Int = (max * 7 + 9) / 10
}

/**
 * Plays the alarm of a page until the person acknowledges each open page.
 * The app plays the alarm, and not the notification: the sound of a
 * notification depends on the alarm sound and the alarm volume of the
 * phone, and a page with a low volume is a page that nobody hears. The
 * alarm plays on the alarm stream, so the silent and the vibrate mode do
 * not stop it, and the do-not-disturb mode stops it only when the person
 * told the phone to stop alarms too.
 */
object PageAlarm {
    private const val TAG = "MagiPage"
    /** The alarm stops after this time; the notification stays. */
    private const val LIMIT_MS = 10 * 60_000L

    private val open = LinkedHashSet<String>()
    private var track: AudioTrack? = null
    private var audio: AudioManager? = null
    private var app: Context? = null
    private const val BEFORE = "page_volume_before"
    private const val RAISED = "page_volume_raised"
    /** The alarm volume from before the page, or -1 when the page did not change it. */
    private var before = -1
    private var raised = -1
    private val main = Handler(Looper.getMainLooper())
    private val limit = Runnable { silence("the time limit") }

    /** A page came: the alarm starts, or goes on for one more page. */
    @Synchronized fun start(context: Context, id: String) {
        if (!open.add(id) || track != null) return
        val app = context.applicationContext
        this.app = app
        val am = app.getSystemService(AudioManager::class.java)
        audio = am
        val max = am.getStreamMaxVolume(AudioManager.STREAM_ALARM)
        val now = am.getStreamVolume(AudioManager.STREAM_ALARM)
        val want = PageSound.floor(max)
        val prefs = app.getSharedPreferences("magi", Context.MODE_PRIVATE)
        if (now < want) {
            runCatching { am.setStreamVolume(AudioManager.STREAM_ALARM, want, 0) }
                .onSuccess {
                    before = now
                    raised = am.getStreamVolume(AudioManager.STREAM_ALARM)
                    prefs.edit().putInt(BEFORE, before).putInt(RAISED, raised).apply()
                }
                .onFailure { Log.w(TAG, "alarm volume: $it") }
        } else if (prefs.getInt(RAISED, -1) == now) {
            // Android stopped the app during a page and started it again: the
            // volume is the volume of that page, and the volume to give back
            // is the one from before it.
            before = prefs.getInt(BEFORE, -1)
            raised = now
        }
        track = runCatching {
            val pcm = PageSound.pcm()
            AudioTrack.Builder()
                .setAudioAttributes(AudioAttributes.Builder().setUsage(AudioAttributes.USAGE_ALARM)
                    .setContentType(AudioAttributes.CONTENT_TYPE_SONIFICATION).build())
                .setAudioFormat(AudioFormat.Builder().setEncoding(AudioFormat.ENCODING_PCM_16BIT)
                    .setSampleRate(PageSound.RATE).setChannelMask(AudioFormat.CHANNEL_OUT_MONO).build())
                .setTransferMode(AudioTrack.MODE_STATIC)
                .setBufferSizeInBytes(pcm.size * 2)
                .build().also {
                    it.write(pcm, 0, pcm.size)
                    it.setLoopPoints(0, pcm.size, -1)
                    it.play()
                }
        }.onFailure { Log.w(TAG, "alarm: $it") }.getOrNull()
        // This line tells why a page made no sound on a phone.
        val dnd = app.getSystemService(NotificationManager::class.java).currentInterruptionFilter
        Log.i(TAG, "page $id: alarm ${if (track != null) "plays" else "failed"}, volume $now to ${am.getStreamVolume(AudioManager.STREAM_ALARM)} of $max, ringer ${am.ringerMode}, do-not-disturb $dnd")
        main.removeCallbacks(limit)
        main.postDelayed(limit, LIMIT_MS)
    }

    /** The person acknowledged the page, or it closed on a different device. */
    @Synchronized fun stop(id: String) {
        if (open.remove(id) && open.isEmpty()) silence("acknowledged")
    }

    /** True while the alarm plays (tests and the log). */
    @Synchronized fun sounding(): Boolean = track != null

    @Synchronized private fun silence(why: String) {
        main.removeCallbacks(limit)
        val t = track ?: return
        track = null
        runCatching { t.pause(); t.flush(); t.release() }
        // Give the volume back, but not when the person changed it during the page.
        val am = audio
        if (am != null && before >= 0 && am.getStreamVolume(AudioManager.STREAM_ALARM) == raised) {
            runCatching { am.setStreamVolume(AudioManager.STREAM_ALARM, before, 0) }
        }
        before = -1
        raised = -1
        app?.getSharedPreferences("magi", Context.MODE_PRIVATE)?.edit()?.remove(BEFORE)?.remove(RAISED)?.apply()
        Log.i(TAG, "the alarm stopped: $why")
    }
}
