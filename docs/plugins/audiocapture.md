# Audio Capture

The audiocapture plugin records audio from microphones, line-in inputs, and
system/desktop audio loopback with **no cgo**, low latency, and **zero heap
allocations** on the capture hot path.

It works directly from Go and native UI apps (no `mygo.Use` required), and also
exports `audiocapture.Plugin` alongside `@mygo-plugins/audiocapture` for webview
pages.

## Quick start

### Record directly to a WAV file

`RecordToWAV` streams samples straight to disk with constant memory usage
(16-bit PCM, 24-bit PCM, or 32-bit float) and finalizes the RIFF header cleanly
when `ctx` cancels or silence timeout fires:

```go
ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
defer cancel()

res, err := audiocapture.RecordToWAV(ctx, "voice.wav", audiocapture.Options{
	Format:   audiocapture.PresetSpeech, // 16 kHz mono (Whisper / STT)
	HighPass: true,                      // remove DC offset & rumble
})
```

### Record directly into an `*audio.Sound`

```go
sound, err := audiocapture.RecordToSound(ctx, audiocapture.Options{
	Format: audiocapture.PresetStudio, // 48 kHz stereo
})
if err == nil {
	sound.Play()
}
```

### Real-time PCM streaming, metering, waveform & VAD

```go
rec, err := audiocapture.Open(audiocapture.Options{
	Format:       audiocapture.PresetSpeech,
	FrameDuration: 20 * time.Millisecond,
	HighPass:     true,
	WaveformBins: 120,
	VAD: &audiocapture.VADOptions{
		AdaptiveNoiseFloor:      true,
		SilenceTimeout:          1500 * time.Millisecond,
		RequireSpeechForTimeout: true,
		PreRoll:                 250 * time.Millisecond,
		TrimSilence:             true,
	},
	OnSpeechStart: func(at time.Duration) { fmt.Println("speech started at", at) },
	OnSpeechEnd:   func(at, dur time.Duration) { fmt.Println("speech ended:", dur) },
})
if err != nil {
	return err
}
defer rec.Close()

if err := rec.Start(); err != nil {
	return err
}

// Stream 16-bit PCM directly into any io.Writer (Whisper, WebSocket, ffmpeg, etc.):
_, err = io.Copy(dst, rec.PCM16Reader(ctx))
```

Poll live levels and rolling waveform peaks lock-free at 60 fps from native UI:

```go
lvl := rec.Level()         // Peak, RMS, PeakDB, RMSDB, Clipped (0 allocs)
peaks := rec.Peaks(scratch) // []audio.Peak for live waveform drawing
```

## Devices & System Audio Loopback

```go
devices, err := audiocapture.Devices()
mic, err := audiocapture.DefaultDevice()
sys, err := audiocapture.SystemDevice()
```

Set `SystemAudio: true` in `Options` to capture desktop/system output audio:

| Platform | Microphone Backend | System Audio Loopback |
| --- | --- | --- |
| macOS | CoreAudio HAL + AudioToolbox `AudioQueueNewInput` (zero Go on RT thread) | CoreAudio Process Tap (`macOS 14.2+`), supports `ExcludePIDs` |
| Windows | WASAPI shared mode (event-driven, `syscall`) | WASAPI `AUDCLNT_STREAMFLAGS_LOOPBACK` on render endpoints |
| Linux | PulseAudio / PipeWire (`libpulse-simple`), fallback to ALSA (`libasound`) | PulseAudio / PipeWire `@DEFAULT_MONITOR@` |
| Browsers (`js/wasm`) | `getUserMedia` + `AudioWorklet` | `getDisplayMedia` audio track |
| iOS / Android | `AVAudioEngine` / `AudioRecord` (`mygo-plugin.json`) | — |

On macOS, requesting microphone access requires `NSMicrophoneUsageDescription`
in `macos.infoPlist` (`mygo.config.ts`), and CoreAudio Process Tap requires
`NSAudioCaptureUsageDescription`. Combine with [PermissionFlow](permissionflow.md)
to check and guide users through permissions.

## Format presets & DSP pipeline

| Preset | Format | Best for |
| --- | --- | --- |
| `PresetSpeech` | 16 kHz, Mono | Whisper, STT, dictation, voice commands |
| `PresetVoice` | 24 kHz, Mono | Realtime Voice AI, VoIP, WebRTC |
| `PresetCD` | 44.1 kHz, Stereo | Music, podcasts |
| `PresetStudio` | 48 kHz, Stereo | Broadcast, video, high-fidelity capture |

The capture pipeline automatically handles:
- **Anti-aliased resampling & channel conversion**: precomputed Kaiser-windowed
  sinc FIR filter (`Resampler`) with >45 dB stopband attenuation and 0 allocs/op.
- **Lock-free SPSC `RingBuffer`**: isolates real-time capture from disk/network jitter.
- **Click-free gain & mute**: `rec.SetGain(v)` and `rec.SetMuted(true)` smoothly ramp over 5 ms.
- **DC-blocking / rumble high-pass filter**: optional 80 Hz 1st-order filter (`HighPass: true`).
- **Voice Activity Detection (`VAD`)**: fixed or adaptive noise floor, pre-roll
  buffering so onset syllables are never clipped, silence trimming, and auto-stop.

## Testing without hardware

Pass `NewToneBackend`, `NewSliceBackend`, or `NewFakeBackend` in `Options.Backend`
to test recording, VAD, resampling, and WAV output deterministically without a
physical microphone.

## WebView usage (`@mygo-plugins/audiocapture`)

Register the plugin before `App.Run`:

```go
mygo.Use(audiocapture.New(audiocapture.PluginOptions{
	Directory: recordingsDir,
}))
```

Install and import in your frontend:

```sh
bun add @mygo-plugins/audiocapture
```

```ts
import { listDevices, startCapture, recordToFile, PRESETS } from "@mygo-plugins/audiocapture";

const devices = await listDevices();

// Stream live PCM16 + VU meter levels:
const session = await startCapture({
  ...PRESETS.speech,
  highPass: true,
  vad: { adaptiveNoiseFloor: true, silenceTimeoutMs: 1500 },
  onLevel: (lvl) => updateMeter(lvl.rmsDB),
});
for await (const chunk of session) {
  ws.send(chunk.pcm16.buffer);
}

// Or record straight to WAV on disk without streaming PCM over IPC:
const rec = await recordToFile("meeting.wav", { ...PRESETS.studio, systemAudio: true });
// ...later:
const summary = await rec.stop();
```

See [examples/audio-capture](../../examples/audio-capture) for a complete native
UI recorder with device picking, live VU meter, waveform canvas, VAD badge,
and instant playback.
