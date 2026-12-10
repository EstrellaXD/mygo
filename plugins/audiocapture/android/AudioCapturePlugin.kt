package dev.mygo

import android.Manifest
import android.content.Context
import android.content.pm.PackageManager
import android.media.AudioDeviceInfo
import android.media.AudioFormat
import android.media.AudioManager
import android.media.AudioRecord
import android.media.MediaRecorder
import android.os.Build
import android.util.Base64
import org.json.JSONArray
import org.json.JSONObject
import java.util.UUID
import java.util.concurrent.atomic.AtomicBoolean

class AudioCapturePlugin : MyGoPlugin {
    private val running = AtomicBoolean(false)
    @Volatile private var activeId: String? = null
    @Volatile private var recorder: AudioRecord? = null
    @Volatile private var worker: Thread? = null

    override fun call(method: String, args: JSONObject, reply: PluginReply) {
        when (method) {
            "devices" -> listDevices(reply)
            "start" -> start(args, reply)
            "stop" -> {
                stop(args.optString("id", ""))
                reply.success(null)
            }
            else -> reply.failure(PluginFailure("NoMethod", method))
        }
    }

    private fun listDevices(reply: PluginReply) {
        val am = PluginHost.context.getSystemService(Context.AUDIO_SERVICE) as AudioManager
        val arr = JSONArray()
        val inputs = am.getDevices(AudioManager.GET_DEVICES_INPUTS)
        inputs.forEachIndexed { idx, info ->
            val name = if (Build.VERSION.SDK_INT >= 28 && !info.productName.isNullOrEmpty()) {
                info.productName.toString()
            } else {
                "Microphone ${idx + 1}"
            }
            val ch = info.channelCounts.maxOrNull() ?: 1
            val rate = info.sampleRates.maxOrNull() ?: 48000
            arr.put(JSONObject()
                .put("id", info.id.toString())
                .put("name", name)
                .put("kind", "microphone")
                .put("channels", ch)
                .put("sampleRate", rate)
                .put("isDefault", idx == 0))
        }
        reply.success(JSONObject().put("devices", arr))
    }

    private fun start(args: JSONObject, reply: PluginReply) {
        if (PluginHost.context.checkSelfPermission(Manifest.permission.RECORD_AUDIO) != PackageManager.PERMISSION_GRANTED) {
            reply.failure(PluginFailure("PermissionDenied", "RECORD_AUDIO permission not granted"))
            return
        }
        stop("")
        val rate = args.optInt("sampleRate", 48000).coerceIn(8000, 48000)
        val channels = if (args.optInt("channels", 1) == 2) 2 else 1
        val frameMs = args.optInt("frameMs", 20).coerceIn(10, 200)
        val chMask = if (channels == 2) AudioFormat.CHANNEL_IN_STEREO else AudioFormat.CHANNEL_IN_MONO
        val minBuf = AudioRecord.getMinBufferSize(rate, chMask, AudioFormat.ENCODING_PCM_16BIT)
        if (minBuf <= 0) {
            reply.failure(PluginFailure("NoDevice", "unsupported AudioRecord format"))
            return
        }
        val chunkBytes = (rate * frameMs / 1000) * channels * 2
        val bufBytes = maxOf(minBuf * 2, chunkBytes * 4)

        val rec = AudioRecord(
            MediaRecorder.AudioSource.MIC,
            rate,
            chMask,
            AudioFormat.ENCODING_PCM_16BIT,
            bufBytes,
        )
        if (rec.state != AudioRecord.STATE_INITIALIZED) {
            rec.release()
            reply.failure(PluginFailure("StartFailed", "AudioRecord failed to initialize"))
            return
        }

        val devId = args.optString("deviceId", "")
        if (devId.isNotEmpty() && Build.VERSION.SDK_INT >= 23) {
            val am = PluginHost.context.getSystemService(Context.AUDIO_SERVICE) as AudioManager
            val target = am.getDevices(AudioManager.GET_DEVICES_INPUTS).firstOrNull { it.id.toString() == devId }
            if (target != null) {
                rec.preferredDevice = target
            }
        }

        val id = UUID.randomUUID().toString()
        activeId = id
        recorder = rec
        running.set(true)
        rec.startRecording()

        val t = Thread({
            val buf = ByteArray(chunkBytes)
            while (running.get() && activeId == id) {
                val read = rec.read(buf, 0, buf.size)
                if (read > 0) {
                    val b64 = Base64.encodeToString(buf, 0, read, Base64.NO_WRAP)
                    PluginHost.emit("audiocapture", "samples", JSONObject()
                        .put("id", id)
                        .put("pcm16", b64))
                } else if (read < 0) {
                    break
                }
            }
        }, "mygo-audiocapture")
        worker = t
        t.start()

        reply.success(JSONObject()
            .put("id", id)
            .put("sampleRate", rate)
            .put("channels", channels))
    }

    private fun stop(id: String) {
        if (id.isNotEmpty() && activeId != null && id != activeId) return
        running.set(false)
        activeId = null
        val rec = recorder
        recorder = null
        try {
            rec?.stop()
        } catch (_: Throwable) {
        }
        try {
            worker?.join(500)
        } catch (_: Throwable) {
        }
        worker = null
        try {
            rec?.release()
        } catch (_: Throwable) {
        }
    }
}
