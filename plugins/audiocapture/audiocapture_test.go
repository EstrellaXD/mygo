package audiocapture

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/audio"
)

func TestRingBufferBasicAndWrapAround(t *testing.T) {
	rb := NewRingBuffer(100)
	if rb.Cap() != 128 {
		t.Fatalf("Cap() = %d, want 128", rb.Cap())
	}

	in := make([]float32, 90)
	for i := range in {
		in[i] = float32(i)
	}
	if n := rb.Write(in); n != 90 {
		t.Fatalf("Write = %d, want 90", n)
	}
	if rb.Available() != 90 {
		t.Fatalf("Available = %d, want 90", rb.Available())
	}

	out := make([]float32, 60)
	if n := rb.Read(out); n != 60 {
		t.Fatalf("Read = %d, want 60", n)
	}
	for i := range 60 {
		if out[i] != float32(i) {
			t.Fatalf("out[%d] = %v, want %d", i, out[i], i)
		}
	}

	// Write 110 more (only 128 - 30 = 98 fit -> 12 dropped), wrapping around.
	in2 := make([]float32, 110)
	for i := range in2 {
		in2[i] = float32(1000 + i)
	}
	if n := rb.Write(in2); n != 98 {
		t.Fatalf("Write wrap = %d, want 98", n)
	}
	if rb.Dropped() != 12 {
		t.Fatalf("Dropped = %d, want 12", rb.Dropped())
	}

	drain := make([]float32, 128)
	if n := rb.Read(drain); n != 128 {
		t.Fatalf("Read full = %d, want 128", n)
	}
	for i := range 30 {
		if drain[i] != float32(60+i) {
			t.Fatalf("drain[%d] = %v, want %d", i, drain[i], 60+i)
		}
	}
	for i := range 98 {
		if drain[30+i] != float32(1000+i) {
			t.Fatalf("drain[%d] = %v, want %d", 30+i, drain[30+i], 1000+i)
		}
	}
	if rb.Available() != 0 {
		t.Fatalf("Available after drain = %d, want 0", rb.Available())
	}
}

func TestRingBufferConcurrentSPSC(t *testing.T) {
	const total = 200_000
	rb := NewRingBuffer(4096)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		chunk := make([]float32, 256)
		sent := 0
		for sent < total {
			n := min(len(chunk), total-sent)
			for i := range n {
				chunk[i] = float32(sent + i)
			}
			w := rb.Write(chunk[:n])
			sent += w
			if w == 0 {
				time.Sleep(time.Microsecond)
			}
		}
	}()

	got := 0
	buf := make([]float32, 313)
	for got < total {
		n := rb.Read(buf)
		for i := range n {
			if buf[i] != float32(got+i) {
				t.Fatalf("sample %d = %v, want %d", got+i, buf[i], got+i)
			}
		}
		got += n
		if n == 0 {
			time.Sleep(time.Microsecond)
		}
	}
	wg.Wait()
}

func TestPCMConversions(t *testing.T) {
	src := []float32{-1.5, -1.0, -0.5, 0, 0.5, 1.0, 1.5, float32(math.NaN())}
	b16 := make([]byte, len(src)*2)
	if n := Float32ToPCM16(b16, src); n != len(b16) {
		t.Fatalf("Float32ToPCM16 = %d, want %d", n, len(b16))
	}
	back := make([]float32, len(src))
	if n := PCM16ToFloat32(back, b16); n != len(src) {
		t.Fatalf("PCM16ToFloat32 = %d, want %d", n, len(src))
	}
	want := []float32{-1.0, -1.0, -0.5, 0, 0.5, 32767.0 / 32768.0, 32767.0 / 32768.0, 0}
	for i := range want {
		if math.Abs(float64(back[i]-want[i])) > 1e-4 {
			t.Fatalf("back[%d] = %v, want %v", i, back[i], want[i])
		}
	}

	b24 := make([]byte, len(src)*3)
	if n := Float32ToPCM24(b24, src); n != len(b24) {
		t.Fatalf("Float32ToPCM24 = %d, want %d", n, len(b24))
	}
}

func TestComputeLevel(t *testing.T) {
	silent := make([]float32, 480)
	lvl := ComputeLevel(silent)
	if lvl.Peak != 0 || lvl.RMS != 0 || lvl.PeakDB != -100 || lvl.RMSDB != -100 || lvl.Clipped {
		t.Fatalf("unexpected silent level: %+v", lvl)
	}

	sine := make([]float32, 4800)
	for i := range sine {
		sine[i] = 0.5 * float32(math.Sin(2*math.Pi*1000*float64(i)/48000))
	}
	lvl = ComputeLevel(sine)
	if math.Abs(float64(lvl.Peak-0.5)) > 0.01 {
		t.Fatalf("Peak = %v, want ~0.5", lvl.Peak)
	}
	wantRMS := 0.5 / math.Sqrt2
	if math.Abs(float64(lvl.RMS)-wantRMS) > 0.01 {
		t.Fatalf("RMS = %v, want ~%v", lvl.RMS, wantRMS)
	}
	if lvl.Clipped {
		t.Fatalf("0.5 sine should not be clipped")
	}

	clipped := []float32{0.1, -1.0, 0.2}
	if !ComputeLevel(clipped).Clipped {
		t.Fatalf("expected Clipped=true for -1.0")
	}
}

func TestHighPassFilterRemovesDC(t *testing.T) {
	hp := newHighPassFilter(48000, 1, 80)
	buf := make([]float32, 48000) // 1 second of DC 0.5 + 1 kHz tone 0.2
	for i := range buf {
		buf[i] = 0.5 + 0.2*float32(math.Sin(2*math.Pi*1000*float64(i)/48000))
	}
	hp.process(buf)
	// Measure second half after transient settles.
	var mean float64
	var sumSq float64
	tail := buf[24000:]
	for _, v := range tail {
		mean += float64(v)
		sumSq += float64(v) * float64(v)
	}
	mean /= float64(len(tail))
	rms := math.Sqrt(sumSq / float64(len(tail)))
	if math.Abs(mean) > 0.005 {
		t.Fatalf("DC mean after high-pass = %v, want ~0", mean)
	}
	wantRMS := 0.2 / math.Sqrt2
	if math.Abs(rms-wantRMS) > 0.01 {
		t.Fatalf("1 kHz tone RMS = %v, want ~%v", rms, wantRMS)
	}
}

func TestResamplerDownsampleAndAntiAliasing(t *testing.T) {
	srcFmt := PresetStudio // 48 kHz stereo
	dstFmt := PresetSpeech // 16 kHz mono

	// 1. Passband test: 1 kHz tone at 48 kHz stereo -> 16 kHz mono.
	r := NewResampler(srcFmt, dstFmt)
	const srcFrames = 48000
	src := make([]float32, srcFrames*2)
	for i := range srcFrames {
		v := 0.8 * float32(math.Sin(2*math.Pi*1000*float64(i)/48000))
		src[i*2] = v
		src[i*2+1] = v
	}
	dst := make([]float32, r.MaxOutputSamples(len(src)))
	n := r.Process(dst, src)
	if n < 15900 || n > 16050 {
		t.Fatalf("downsampled samples = %d, want ~16000", n)
	}
	passLvl := ComputeLevel(dst[500 : n-500])
	wantRMS := float32(0.8 / math.Sqrt2)
	if math.Abs(float64(passLvl.RMS-wantRMS)) > 0.03 {
		t.Fatalf("passband 1 kHz RMS = %v, want ~%v", passLvl.RMS, wantRMS)
	}

	// 2. Anti-aliasing test: 12 kHz tone (above 8 kHz Nyquist of 16 kHz output)
	// must be strongly attenuated rather than aliasing down to 4 kHz.
	r.Reset()
	for i := range srcFrames {
		v := 0.8 * float32(math.Sin(2*math.Pi*12000*float64(i)/48000))
		src[i*2] = v
		src[i*2+1] = v
	}
	n = r.Process(dst, src)
	stopLvl := ComputeLevel(dst[500 : n-500])
	attenuationDB := passLvl.RMSDB - stopLvl.RMSDB
	if attenuationDB < 45 {
		t.Fatalf("anti-aliasing attenuation = %.1f dB, want >= 45 dB (stopRMS=%.5f)", attenuationDB, stopLvl.RMS)
	}
}

func TestWAVWriterAndAudioDecoderRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name string
		enc  WAVEncoding
		tol  float64
	}{
		{"pcm16", WAVPCM16, 2e-4},
		{"pcm24", WAVPCM24, 1e-5},
		{"float32", WAVFloat32, 1e-6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.name+".wav")
			f, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			ww, err := NewWAVWriter(f, PresetCD, tc.enc)
			if err != nil {
				t.Fatal(err)
			}
			samples := make([]float32, 4410*2) // 100 ms stereo
			for i := range 4410 {
				samples[i*2] = 0.6 * float32(math.Sin(2*math.Pi*440*float64(i)/44100))
				samples[i*2+1] = -0.4 * float32(math.Cos(2*math.Pi*880*float64(i)/44100))
			}
			if err := ww.WriteFloat32(samples); err != nil {
				t.Fatal(err)
			}
			if err := ww.Close(); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}

			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			dec, fmtName, err := audio.NewDecoder(bytes.NewReader(raw))
			if err != nil {
				t.Fatalf("audio.NewDecoder failed: %v", err)
			}
			if fmtName != "wav" {
				t.Fatalf("format = %q, want wav", fmtName)
			}
			if dec.SampleRate() != 44100 || dec.Channels() != 2 || dec.Len() != 4410 {
				t.Fatalf("decoded metadata = %d Hz, %d ch, %d frames", dec.SampleRate(), dec.Channels(), dec.Len())
			}
			got := make([]float32, len(samples))
			n, err := dec.Read(got)
			if err != nil && !errors.Is(err, io.EOF) {
				t.Fatal(err)
			}
			if n != len(samples) {
				t.Fatalf("decoded %d samples, want %d", n, len(samples))
			}
			for i := range samples {
				if math.Abs(float64(got[i]-samples[i])) > tc.tol {
					t.Fatalf("sample[%d] = %v, want %v (tol %v)", i, got[i], samples[i], tc.tol)
				}
			}
		})
	}
}

func TestRecorderVADSpeechSilenceTimeoutAndTrim(t *testing.T) {
	// 16 kHz mono: 400 ms silence, 600 ms speech (440 Hz tone), 1000 ms silence.
	const rate = 16000
	s1 := make([]float32, rate*4/10)
	s2 := make([]float32, rate*6/10)
	for i := range s2 {
		s2[i] = 0.5 * float32(math.Sin(2*math.Pi*440*float64(i)/rate))
	}
	s3 := make([]float32, rate)
	all := append(append(s1, s2...), s3...)

	var starts, ends, timeouts atomic.Int32
	rec, err := Open(Options{
		Format:        PresetSpeech,
		FrameDuration: 20 * time.Millisecond,
		Backend:       NewSliceBackend(PresetSpeech, all),
		VAD: &VADOptions{
			ThresholdDB:             -35,
			MinSpeech:               60 * time.Millisecond,
			MinSilence:              120 * time.Millisecond,
			SilenceTimeout:          400 * time.Millisecond,
			RequireSpeechForTimeout: true,
			PreRoll:                 100 * time.Millisecond,
			TrimSilence:             true,
		},
		OnSpeechStart:    func(time.Duration) { starts.Add(1) },
		OnSpeechEnd:      func(time.Duration, time.Duration) { ends.Add(1) },
		OnSilenceTimeout: func(time.Duration) { timeouts.Add(1) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rec.Close()

	if err := rec.Start(); err != nil {
		t.Fatal(err)
	}

	var captured []float32
	buf := make([]float32, 512)
	for {
		n, err := rec.ReadFloat32(context.Background(), buf)
		if n > 0 {
			captured = append(captured, buf[:n]...)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}

	if starts.Load() != 1 {
		t.Fatalf("speech starts = %d, want 1", starts.Load())
	}
	if ends.Load() != 1 {
		t.Fatalf("speech ends = %d, want 1", ends.Load())
	}
	if timeouts.Load() != 1 || !rec.StoppedBySilence() {
		t.Fatalf("expected silence timeout stop (timeouts=%d, stopped=%v)", timeouts.Load(), rec.StoppedBySilence())
	}
	// With TrimSilence + 100ms PreRoll, captured audio should be smaller than full 2.0s
	// and contain speech + pre-roll (~0.7s - 0.9s).
	dur := PresetSpeech.DurationForFrames(int64(len(captured)))
	if dur < 550*time.Millisecond || dur > 1100*time.Millisecond {
		t.Fatalf("trimmed captured duration = %v, expected ~700-900ms", dur)
	}
}

func TestRecorderLifecycleControlsAndPCM16Reader(t *testing.T) {
	rec, err := Open(Options{
		Format:        PresetSpeech,
		FrameDuration: 20 * time.Millisecond,
		WaveformBins:  32,
		HighPass:      true,
		Backend:       NewToneBackend(440, 0.5, PresetStudio, 0, false),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rec.Close()

	if rec.State() != StateIdle {
		t.Fatalf("initial state = %v, want idle", rec.State())
	}
	if err := rec.Pause(); !errors.Is(err, ErrNotRecording) {
		t.Fatalf("Pause while idle = %v, want ErrNotRecording", err)
	}
	if err := rec.Start(); err != nil {
		t.Fatal(err)
	}
	if err := rec.Start(); !errors.Is(err, ErrAlreadyStarted) {
		t.Fatalf("second Start = %v, want ErrAlreadyStarted", err)
	}

	// Read 100 ms of PCM16 via PCM16Reader.
	wantBytes := 16000 / 10 * 2
	got := make([]byte, wantBytes)
	if _, err := io.ReadFull(rec.PCM16Reader(context.Background()), got); err != nil {
		t.Fatalf("ReadFull PCM16Reader: %v", err)
	}

	lvl := rec.Level()
	if lvl.Peak < 0.2 {
		t.Fatalf("expected non-silent Level(), got %+v", lvl)
	}
	peaks := rec.Peaks(nil)
	if len(peaks) == 0 {
		t.Fatalf("expected live waveform peaks")
	}

	// Pause & Resume.
	if err := rec.Pause(); err != nil {
		t.Fatal(err)
	}
	if rec.State() != StatePaused {
		t.Fatalf("state = %v, want paused", rec.State())
	}
	if err := rec.Resume(); err != nil {
		t.Fatal(err)
	}
	if rec.State() != StateRecording {
		t.Fatalf("state = %v, want recording", rec.State())
	}

	// Gain and mute chaining.
	rec.SetGain(0.5).SetMuted(true)
	if rec.Gain() != 0.5 || !rec.Muted() {
		t.Fatalf("Gain=%v Muted=%v", rec.Gain(), rec.Muted())
	}
	rec.SetMuted(false)

	if err := rec.Stop(); err != nil {
		t.Fatal(err)
	}
	if rec.State() != StateIdle {
		t.Fatalf("state after Stop = %v, want idle", rec.State())
	}

	// Restart after Stop.
	if err := rec.Start(); err != nil {
		t.Fatalf("restart Start failed: %v", err)
	}
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	if rec.State() != StateClosed {
		t.Fatalf("state after Close = %v, want closed", rec.State())
	}
	if err := rec.Start(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Start after Close = %v, want ErrClosed", err)
	}
}

func TestRecordToWAVAndRecordToSound(t *testing.T) {
	// 0.25 s at 48 kHz stereo -> downsampled to 16 kHz mono WAV.
	path := filepath.Join(t.TempDir(), "memo.wav")
	res, err := RecordToWAV(context.Background(), path, Options{
		Format:  PresetSpeech,
		Backend: NewToneBackend(660, 0.4, PresetStudio, 12000, false),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != path || res.Frames < 3900 || res.Bytes <= wavHeaderLen {
		t.Fatalf("unexpected RecordToWAV result: %+v", res)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s, err := audio.DecodeSound(data)
	if err != nil {
		t.Fatalf("audio.DecodeSound failed: %v", err)
	}
	if s.Duration() < 200*time.Millisecond {
		t.Fatalf("decoded duration = %v, want ~250ms", s.Duration())
	}

	// RecordToSound directly.
	snd, err := RecordToSound(context.Background(), Options{
		Format:  PresetVoice,
		Backend: NewToneBackend(440, 0.5, PresetVoice, 4800, false), // 200 ms
	})
	if err != nil {
		t.Fatal(err)
	}
	if snd.Duration() != 200*time.Millisecond {
		t.Fatalf("RecordToSound duration = %v, want 200ms", snd.Duration())
	}
}

func TestHotPathZeroAllocs(t *testing.T) {
	// Verify every DSP hot-path primitive allocates 0 heap objects per call.
	rb := NewRingBuffer(4096)
	src := make([]float32, 960)
	dst := make([]float32, 960)
	for i := range src {
		src[i] = 0.25 * float32(math.Sin(float64(i)*0.1))
	}
	pcm16 := make([]byte, len(src)*2)
	pcm24 := make([]byte, len(src)*3)

	if a := testing.AllocsPerRun(100, func() {
		rb.Write(src)
		rb.Read(dst)
	}); a != 0 {
		t.Fatalf("RingBuffer Write/Read allocs = %v, want 0", a)
	}

	if a := testing.AllocsPerRun(100, func() {
		_ = ComputeLevel(src)
	}); a != 0 {
		t.Fatalf("ComputeLevel allocs = %v, want 0", a)
	}

	if a := testing.AllocsPerRun(100, func() {
		Float32ToPCM16(pcm16, src)
	}); a != 0 {
		t.Fatalf("Float32ToPCM16 allocs = %v, want 0", a)
	}

	if a := testing.AllocsPerRun(100, func() {
		Float32ToPCM24(pcm24, src)
	}); a != 0 {
		t.Fatalf("Float32ToPCM24 allocs = %v, want 0", a)
	}

	resampler := NewResampler(PresetStudio, PresetSpeech)
	stereo := make([]float32, 960*2)
	resOut := make([]float32, resampler.MaxOutputSamples(len(stereo)))
	// Warm up once.
	resampler.Process(resOut, stereo)
	if a := testing.AllocsPerRun(100, func() {
		resampler.Process(resOut, stereo)
	}); a != 0 {
		t.Fatalf("Resampler.Process allocs = %v, want 0", a)
	}

	vad := NewVAD(VADOptions{AdaptiveNoiseFloor: true})
	lvl := ComputeLevel(src)
	if a := testing.AllocsPerRun(100, func() {
		vad.Process(lvl, 20*time.Millisecond)
	}); a != 0 {
		t.Fatalf("VAD.Process allocs = %v, want 0", a)
	}
}

func BenchmarkRingBufferWriteRead(b *testing.B) {
	rb := NewRingBuffer(4096)
	src := make([]float32, 960)
	dst := make([]float32, 960)
	b.ReportAllocs()
	for b.Loop() {
		rb.Write(src)
		rb.Read(dst)
	}
}

func BenchmarkResampler48kStereoTo16kMono(b *testing.B) {
	r := NewResampler(PresetStudio, PresetSpeech)
	src := make([]float32, 960*2) // 20 ms @ 48 kHz stereo
	dst := make([]float32, r.MaxOutputSamples(len(src)))
	r.Process(dst, src)
	b.ReportAllocs()
	for b.Loop() {
		r.Process(dst, src)
	}
}

func BenchmarkFloat32ToPCM16(b *testing.B) {
	src := make([]float32, 960)
	dst := make([]byte, len(src)*2)
	b.ReportAllocs()
	for b.Loop() {
		Float32ToPCM16(dst, src)
	}
}

func BenchmarkComputeLevel(b *testing.B) {
	src := make([]float32, 960)
	b.ReportAllocs()
	for b.Loop() {
		_ = ComputeLevel(src)
	}
}
