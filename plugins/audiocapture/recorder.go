package audiocapture

import (
	"context"
	"errors"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/audio"
)

const (
	defaultFrameDuration  = 20 * time.Millisecond
	minFrameDuration      = 5 * time.Millisecond
	maxFrameDuration      = 200 * time.Millisecond
	defaultBufferDuration = 2 * time.Second
)

// Recorder manages an audio capture session with real-time resampling,
// metering, optional high-pass filtering, smooth gain/mute control, VAD,
// rolling waveform peaks, and both push (OnSamples) and pull (ReadFloat32 /
// ReadPCM16) consumption.
//
// Every method on Recorder is safe to call from any goroutine.
type Recorder struct {
	opts    Options
	format  Format
	backend Backend

	mu         sync.Mutex
	state      State
	stream     Stream
	runDone    chan struct{}
	stopping   atomic.Bool
	lastErr    error
	stoppedVAD atomic.Bool

	// Lock-free hot-path state.
	ring        *RingBuffer
	ready       chan struct{}
	gainBits    atomic.Uint32 // math.Float32bits(gain)
	muted       atomic.Bool
	paused      atomic.Bool
	levelPacked atomic.Uint64 // low 32: peak bits, high 32: rms bits
	speaking    atomic.Bool
	totalFrames atomic.Uint64

	// Optional rolling waveform ring.
	waveform *waveformRing

	// Pull-mode consumer scratch for ReadPCM16 (serialized by readMu).
	readMu     sync.Mutex
	pcmScratch []float32
}

// Open creates a new [Recorder] configured by opts in [StateIdle]. Call Start
// to open the hardware device and begin capturing, and Close when finished.
func Open(opts Options) (*Recorder, error) {
	f, err := opts.Format.normalize()
	if err != nil {
		return nil, err
	}
	if opts.FrameDuration <= 0 {
		opts.FrameDuration = defaultFrameDuration
	}
	if opts.FrameDuration < minFrameDuration {
		opts.FrameDuration = minFrameDuration
	}
	if opts.FrameDuration > maxFrameDuration {
		opts.FrameDuration = maxFrameDuration
	}
	if opts.BufferDuration <= 0 {
		opts.BufferDuration = defaultBufferDuration
	}
	if opts.Gain <= 0 {
		opts.Gain = 1.0
	}
	backend := opts.Backend
	if backend == nil {
		backend = defaultBackend()
	}

	bufFrames := max(f.FramesForDuration(opts.BufferDuration), f.FramesForDuration(opts.FrameDuration)*4)
	r := &Recorder{
		opts:    opts,
		format:  f,
		backend: backend,
		state:   StateIdle,
		ring:    NewRingBuffer(bufFrames * f.Channels),
		ready:   make(chan struct{}, 1),
	}
	r.gainBits.Store(math.Float32bits(opts.Gain))
	r.muted.Store(opts.Muted)
	if opts.WaveformBins > 0 {
		r.waveform = newWaveformRing(opts.WaveformBins)
	}
	return r, nil
}

// Start opens the audio input stream and begins capturing. Calling Start again
// after Stop begins a fresh capture session.
func (r *Recorder) Start() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state == StateClosed {
		return ErrClosed
	}
	if r.state == StateRecording || r.state == StatePaused {
		return ErrAlreadyStarted
	}

	req := StreamRequest{
		DeviceID:      r.opts.DeviceID,
		SystemAudio:   r.opts.SystemAudio,
		ExcludePIDs:   append([]int(nil), r.opts.ExcludePIDs...),
		Format:        r.format,
		FrameDuration: r.opts.FrameDuration,
	}
	stream, err := r.backend.Open(req)
	if err != nil {
		return err
	}

	r.ring.Reset()
	r.totalFrames.Store(0)
	r.speaking.Store(false)
	r.levelPacked.Store(0)
	r.paused.Store(false)
	r.stopping.Store(false)
	r.stoppedVAD.Store(false)
	r.lastErr = nil
	if r.waveform != nil {
		r.waveform.reset()
	}

	done := make(chan struct{})
	r.stream = stream
	r.runDone = done
	r.state = StateRecording

	go r.run(stream, done)
	return nil
}

// Pause temporarily pauses audio emission and duration accumulation without
// closing the hardware device. Call Resume to continue.
func (r *Recorder) Pause() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state == StateClosed {
		return ErrClosed
	}
	if r.state != StateRecording {
		return ErrNotRecording
	}
	r.paused.Store(true)
	r.state = StatePaused
	return nil
}

// Resume resumes a paused recording session.
func (r *Recorder) Resume() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state == StateClosed {
		return ErrClosed
	}
	if r.state != StatePaused {
		return ErrNotRecording
	}
	r.paused.Store(false)
	r.state = StateRecording
	return nil
}

// Stop stops the active capture session, closes the underlying hardware stream,
// and waits for the capture goroutine to exit. Samples already buffered in the
// ring buffer remain readable via ReadFloat32 / ReadPCM16 until drained.
func (r *Recorder) Stop() error {
	r.mu.Lock()
	if r.state == StateClosed {
		r.mu.Unlock()
		return nil
	}
	stream := r.stream
	done := r.runDone
	if stream == nil {
		r.mu.Unlock()
		return nil
	}
	r.stopping.Store(true)
	r.mu.Unlock()

	_ = stream.Close()
	if done != nil {
		<-done
	}
	return nil
}

// Close stops any active capture and permanently closes the Recorder.
func (r *Recorder) Close() error {
	_ = r.Stop()
	r.mu.Lock()
	r.state = StateClosed
	r.mu.Unlock()
	r.signalReady()
	return nil
}

// State returns the current lifecycle state of the Recorder.
func (r *Recorder) State() State {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}

// Format returns the Recorder's output audio format.
func (r *Recorder) Format() Format { return r.format }

// Duration returns the active recorded duration (excluding paused time).
func (r *Recorder) Duration() time.Duration {
	return r.format.DurationForFrames(int64(r.totalFrames.Load()))
}

// DroppedFrames returns the number of frames dropped due to consumer backpressure.
func (r *Recorder) DroppedFrames() uint64 {
	return r.ring.Dropped() / uint64(r.format.Channels)
}

// Speaking reports whether VAD currently detects speech.
func (r *Recorder) Speaking() bool { return r.speaking.Load() }

// StoppedBySilence reports whether the last session stopped because
// VADOptions.SilenceTimeout elapsed.
func (r *Recorder) StoppedBySilence() bool { return r.stoppedVAD.Load() }

// Err returns any fatal stream error that ended the last session.
func (r *Recorder) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastErr
}

// SetGain sets the linear gain multiplier (clamped to >= 0), smoothly ramped
// over 5 ms to prevent clicks. Returns r for chaining.
func (r *Recorder) SetGain(gain float32) *Recorder {
	if gain < 0 || gain != gain {
		gain = 0
	}
	r.gainBits.Store(math.Float32bits(gain))
	return r
}

// Gain returns the current linear gain multiplier.
func (r *Recorder) Gain() float32 {
	return math.Float32frombits(r.gainBits.Load())
}

// SetMuted mutes or unmutes captured audio with a smooth 5 ms ramp. Returns r
// for chaining.
func (r *Recorder) SetMuted(muted bool) *Recorder {
	r.muted.Store(muted)
	return r
}

// Muted reports whether capture is currently muted.
func (r *Recorder) Muted() bool { return r.muted.Load() }

// Level returns the most recent chunk's peak, RMS, dBFS, and clipping info.
// Lock-free and zero-allocation: safe to poll at 60 fps from a UI loop.
func (r *Recorder) Level() Level {
	packed := r.levelPacked.Load()
	peak := math.Float32frombits(uint32(packed))
	rms := math.Float32frombits(uint32(packed >> 32))
	return Level{
		Peak:    peak,
		RMS:     rms,
		PeakDB:  linearToDB(peak),
		RMSDB:   linearToDB(rms),
		Clipped: peak >= 0.999,
	}
}

// Peaks copies the rolling live waveform peaks (enabled via Options.WaveformBins)
// in chronological order into dst and returns the populated slice.
func (r *Recorder) Peaks(dst []audio.Peak) []audio.Peak {
	if r.waveform == nil {
		return dst[:0]
	}
	return r.waveform.snapshot(dst)
}

// ReadFloat32 reads interleaved float32 samples from the lock-free capture ring
// buffer into dst (always a whole number of frames). It blocks until samples
// arrive, ctx is canceled, or recording stops and the buffer is drained (in
// which case it returns 0, io.EOF, or the stream error if capture failed).
func (r *Recorder) ReadFloat32(ctx context.Context, dst []float32) (int, error) {
	ch := r.format.Channels
	dst = dst[:len(dst)/ch*ch]
	if len(dst) == 0 {
		return 0, nil
	}
	for {
		if n := r.ring.Read(dst); n > 0 {
			// Ensure we never return a partial frame if ring ever held one.
			return n, nil
		}
		r.mu.Lock()
		st := r.state
		done := r.runDone
		err := r.lastErr
		r.mu.Unlock()

		if st == StateIdle || st == StateClosed {
			// Final drain check after state check to avoid missing tail samples.
			if n := r.ring.Read(dst); n > 0 {
				return n, nil
			}
			if err != nil {
				return 0, err
			}
			return 0, io.EOF
		}

		select {
		case <-r.ready:
		case <-done:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}

// ReadPCM16 reads little-endian signed 16-bit PCM bytes directly from the
// capture ring buffer into dst (always a whole number of frames). Ideal for
// feeding speech-to-text APIs, WebSockets, or encoders.
func (r *Recorder) ReadPCM16(ctx context.Context, dst []byte) (int, error) {
	frameBytes := r.format.Channels * 2
	maxFrames := len(dst) / frameBytes
	if maxFrames == 0 {
		return 0, nil
	}
	r.readMu.Lock()
	defer r.readMu.Unlock()

	need := maxFrames * r.format.Channels
	if cap(r.pcmScratch) < need {
		r.pcmScratch = make([]float32, need)
	}
	n, err := r.ReadFloat32(ctx, r.pcmScratch[:need])
	if n == 0 {
		return 0, err
	}
	written := Float32ToPCM16(dst, r.pcmScratch[:n])
	return written, err
}

// PCM16Reader returns an io.Reader streaming little-endian signed 16-bit PCM
// bytes until ctx is canceled or recording stops.
func (r *Recorder) PCM16Reader(ctx context.Context) io.Reader {
	return &pcm16Reader{r: r, ctx: ctx}
}

type pcm16Reader struct {
	r   *Recorder
	ctx context.Context
}

func (p *pcm16Reader) Read(dst []byte) (int, error) {
	return p.r.ReadPCM16(p.ctx, dst)
}

func (r *Recorder) signalReady() {
	select {
	case r.ready <- struct{}{}:
	default:
	}
}

func (r *Recorder) run(stream Stream, done chan struct{}) {
	defer func() {
		_ = stream.Close()
		r.mu.Lock()
		if r.stream == stream {
			r.stream = nil
			r.runDone = nil
			if r.state != StateClosed {
				r.state = StateIdle
			}
		}
		r.mu.Unlock()
		close(done)
		r.signalReady()
	}()

	srcFmt := stream.Format()
	dstFmt := r.format

	needResample := srcFmt.SampleRate != dstFmt.SampleRate || srcFmt.Channels != dstFmt.Channels
	var resampler *Resampler
	if needResample {
		resampler = NewResampler(srcFmt, dstFmt)
	}

	rawFrames := max(1, srcFmt.FramesForDuration(r.opts.FrameDuration))
	rawBuf := make([]float32, rawFrames*srcFmt.Channels)

	var outBuf []float32
	if needResample {
		outBuf = make([]float32, resampler.MaxOutputSamples(len(rawBuf))+dstFmt.Channels*16)
	}

	var hp *highPassFilter
	if r.opts.HighPass {
		hp = newHighPassFilter(dstFmt.SampleRate, dstFmt.Channels, 80)
	}

	initialGain := r.Gain()
	if r.Muted() {
		initialGain = 0
	}
	ramp := newGainRamp(dstFmt.SampleRate, dstFmt.Channels, initialGain)

	var vad *VAD
	var preRoll *preRollBuffer
	var preRollBuf []float32
	trimSilence := false
	if r.opts.VAD != nil {
		vad = NewVAD(*r.opts.VAD)
		trimSilence = r.opts.VAD.TrimSilence
		if trimSilence && r.opts.VAD.PreRoll > 0 {
			preSamples := dstFmt.FramesForDuration(r.opts.VAD.PreRoll) * dstFmt.Channels
			preRoll = newPreRollBuffer(preSamples)
			preRollBuf = make([]float32, preSamples)
		}
	}

	emit := func(samples []float32, lvl Level, ts time.Time, speaking bool) {
		frames := len(samples) / dstFmt.Channels
		if frames == 0 {
			return
		}
		prevFrames := r.totalFrames.Add(uint64(frames)) - uint64(frames)
		r.ring.Write(samples)
		r.signalReady()

		if r.opts.OnLevel != nil {
			r.opts.OnLevel(lvl)
		}
		if r.opts.OnSamples != nil {
			r.opts.OnSamples(samples, FrameInfo{
				Frames:    frames,
				Format:    dstFmt,
				Position:  dstFmt.DurationForFrames(int64(prevFrames)),
				Timestamp: ts,
				Level:     lvl,
				Speaking:  speaking,
			})
		}
	}

	for {
		n, err := stream.Read(rawBuf)
		if n > 0 {
			n -= n % srcFmt.Channels
		}
		if n > 0 && !r.paused.Load() {
			ts := time.Now()
			var chunk []float32
			if needResample {
				needCap := resampler.MaxOutputSamples(n)
				if cap(outBuf) < needCap {
					outBuf = make([]float32, needCap)
				}
				m := resampler.Process(outBuf[:cap(outBuf)], rawBuf[:n])
				chunk = outBuf[:m]
			} else {
				chunk = rawBuf[:n]
			}

			if len(chunk) > 0 {
				if hp != nil {
					hp.process(chunk)
				}
				targetGain := r.Gain()
				if r.Muted() {
					targetGain = 0
				}
				ramp.apply(chunk, targetGain)

				lvl := ComputeLevel(chunk)
				packed := uint64(math.Float32bits(lvl.Peak)) | (uint64(math.Float32bits(lvl.RMS)) << 32)
				r.levelPacked.Store(packed)

				if r.waveform != nil {
					r.waveform.push(chunk)
				}

				if vad != nil {
					chunkDur := dstFmt.DurationForFrames(int64(len(chunk) / dstFmt.Channels))
					ev := vad.Process(lvl, chunkDur)
					speaking := vad.Speaking()
					r.speaking.Store(speaking)
					pos := r.Duration()

					switch ev {
					case VADSpeechStart:
						if r.opts.OnSpeechStart != nil {
							r.opts.OnSpeechStart(pos)
						}
						if trimSilence && preRoll != nil {
							flushed := preRoll.drain(preRollBuf)
							if len(flushed) > 0 {
								emit(flushed, ComputeLevel(flushed), ts, true)
							}
						}
					case VADSpeechEnd:
						if r.opts.OnSpeechEnd != nil {
							r.opts.OnSpeechEnd(pos, vad.LastSpeechDuration())
						}
					case VADSilenceTimeout:
						r.stoppedVAD.Store(true)
						if r.opts.OnSilenceTimeout != nil {
							r.opts.OnSilenceTimeout(pos)
						}
						return
					}

					if !trimSilence || speaking {
						emit(chunk, lvl, ts, speaking)
					} else if preRoll != nil {
						preRoll.push(chunk)
					}
				} else {
					emit(chunk, lvl, ts, false)
				}
			}
		}

		if err != nil {
			if r.stopping.Load() || errors.Is(err, io.EOF) {
				return
			}
			r.mu.Lock()
			r.lastErr = err
			r.mu.Unlock()
			if r.opts.OnError != nil {
				r.opts.OnError(err)
			}
			return
		}
	}
}
