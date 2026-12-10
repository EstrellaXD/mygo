package audiocapture

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo"
)

// PluginOptions configures the webview [Plugin] created by [New]. Go and native
// UI apps call [Open], [RecordToWAV], and [RecordToSound] directly without
// registering the plugin.
type PluginOptions struct {
	// Directory is where pages may write WAV recordings when CaptureRequest.FileName
	// is set. Defaults to filepath.Join(mygo.App.Path(mygo.PathUserData), "recordings").
	Directory string
	// Allow, when set, is asked before every capture session starts and may
	// reject it.
	Allow func(ctx context.Context, req CaptureRequest) bool
	// MaxSessionsPerPage limits concurrent capture sessions per page (default 4).
	MaxSessionsPerPage int
	// Backend overrides the audio backend used by the plugin (for tests).
	Backend Backend
}

// Plugin is the official webview plugin with default options. Register it with
// mygo.Use(audiocapture.Plugin) when web pages import @mygo-plugins/audiocapture.
var Plugin = New(PluginOptions{})

// New creates a configured mygo.Plugin for @mygo-plugins/audiocapture.
func New(opts PluginOptions) mygo.Plugin {
	if opts.MaxSessionsPerPage == 0 {
		opts.MaxSessionsPerPage = 4
	}
	s := &pluginService{
		opts:     opts,
		sessions: make(map[string]*pluginSession),
	}
	return mygo.Plugin{
		Name:    "audiocapture",
		Service: s,
		Setup: func() error {
			if opts.MaxSessionsPerPage < 0 {
				return errors.New("audiocapture: MaxSessionsPerPage must not be negative")
			}
			mygo.App.OnQuit(s.shutdown)
			return nil
		},
	}
}

// CaptureRequest is sent by @mygo-plugins/audiocapture to start a capture session.
type CaptureRequest struct {
	DeviceID        string      `json:"deviceId,omitzero"`
	SystemAudio     bool        `json:"systemAudio,omitzero"`
	SampleRate      int         `json:"sampleRate,omitzero"`
	Channels        int         `json:"channels,omitzero"`
	FrameMs         int         `json:"frameMs,omitzero"`
	Gain            float32     `json:"gain,omitzero"`
	Muted           bool        `json:"muted,omitzero"`
	HighPass        bool        `json:"highPass,omitzero"`
	StreamPCM       bool        `json:"streamPCM,omitzero"`
	FileName        string      `json:"fileName,omitzero"`
	WAVEncoding     string      `json:"wavEncoding,omitzero"` // "pcm16", "pcm24", "float32"
	VAD             *VADRequest `json:"vad,omitzero"`
}

// VADRequest configures VAD from JavaScript using millisecond durations.
type VADRequest struct {
	ThresholdDB             float32 `json:"thresholdDB,omitzero"`
	AdaptiveNoiseFloor      bool    `json:"adaptiveNoiseFloor,omitzero"`
	NoiseMarginDB           float32 `json:"noiseMarginDB,omitzero"`
	MinSpeechMs             int     `json:"minSpeechMs,omitzero"`
	MinSilenceMs            int     `json:"minSilenceMs,omitzero"`
	SilenceTimeoutMs        int     `json:"silenceTimeoutMs,omitzero"`
	RequireSpeechForTimeout bool    `json:"requireSpeechForTimeout,omitzero"`
	PreRollMs               int     `json:"preRollMs,omitzero"`
	TrimSilence             bool    `json:"trimSilence,omitzero"`
}

// StreamPart is streamed over mygo.Channel to @mygo-plugins/audiocapture.
type StreamPart struct {
	Type       string  `json:"type"` // "ready", "audio", "level", "speech-start", "speech-end"
	ID         string  `json:"id,omitzero"`
	Format     *Format `json:"format,omitzero"`
	PCM16      string  `json:"pcm16,omitzero"`
	Level      *Level  `json:"level,omitzero"`
	PositionMs int64   `json:"positionMs,omitzero"`
	DurationMs int64   `json:"durationMs,omitzero"`
	Speaking   bool    `json:"speaking,omitzero"`
}

// CaptureOutcome is returned when a streaming capture session ends.
type CaptureOutcome struct {
	FileName         string `json:"fileName,omitzero"`
	Format           Format `json:"format,omitzero"`
	Frames           int64  `json:"frames,omitzero"`
	Bytes            int64  `json:"bytes,omitzero"`
	DurationMs       int64  `json:"durationMs,omitzero"`
	DroppedFrames    uint64 `json:"droppedFrames,omitzero"`
	StoppedBySilence bool   `json:"stoppedBySilence,omitzero"`
	Code             string `json:"code,omitzero"`
	Message          string `json:"message,omitzero"`
}

// ControlRequest mutates an active webview capture session.
type ControlRequest struct {
	ID     string  `json:"id"`
	Action string  `json:"action"` // "pause", "resume", "stop", "mute", "unmute", "gain"
	Gain   float32 `json:"gain,omitzero"`
}

type pluginSession struct {
	id   string
	page any
	rec  *Recorder
}

type pluginService struct {
	opts     PluginOptions
	mu       sync.Mutex
	sessions map[string]*pluginSession
}

func (s *pluginService) backend() Backend {
	if s.opts.Backend != nil {
		return s.opts.Backend
	}
	return defaultBackend()
}

func (s *pluginService) Devices() ([]Device, error) {
	return s.backend().Devices()
}

func (s *pluginService) Start(ctx context.Context, req CaptureRequest, ch *mygo.Channel[StreamPart]) (CaptureOutcome, error) {
	return s.startStream(ctx, mygo.CallerPage(ctx), req, ch.Send), nil
}

func (s *pluginService) startStream(ctx context.Context, page any, req CaptureRequest, send func(StreamPart) error) CaptureOutcome {
	if s.opts.Allow != nil && !s.opts.Allow(ctx, req) {
		return CaptureOutcome{Code: "denied", Message: "audio capture denied"}
	}

	s.mu.Lock()
	pageCount := 0
	for _, sess := range s.sessions {
		if sess.page == page {
			pageCount++
		}
	}
	if s.opts.MaxSessionsPerPage > 0 && pageCount >= s.opts.MaxSessionsPerPage {
		s.mu.Unlock()
		return CaptureOutcome{Code: "limit", Message: "too many active audio capture sessions"}
	}
	id := randomSessionID()
	sess := &pluginSession{id: id, page: page}
	s.sessions[id] = sess
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.sessions, id)
		s.mu.Unlock()
	}()

	// Optional sandboxed WAV file recording.
	var (
		wavFile   *os.File
		wavWriter *WAVWriter
		filePath  string
	)
	if req.FileName != "" {
		if !validFileName(req.FileName) {
			return CaptureOutcome{Code: "invalid-file", Message: "fileName must be a plain filename without path separators"}
		}
		dir := s.opts.Directory
		if dir == "" {
			base, err := mygo.App.Path(mygo.PathUserData)
			if err != nil {
				return CaptureOutcome{Code: "io", Message: err.Error()}
			}
			dir = filepath.Join(base, "recordings")
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return CaptureOutcome{Code: "io", Message: err.Error()}
		}
		filePath = filepath.Join(dir, req.FileName)
		f, err := os.Create(filePath)
		if err != nil {
			return CaptureOutcome{Code: "io", Message: err.Error()}
		}
		wavFile = f
	}

	var vadOpts *VADOptions
	if req.VAD != nil {
		vadOpts = &VADOptions{
			ThresholdDB:             req.VAD.ThresholdDB,
			AdaptiveNoiseFloor:      req.VAD.AdaptiveNoiseFloor,
			NoiseMarginDB:           req.VAD.NoiseMarginDB,
			MinSpeech:               time.Duration(req.VAD.MinSpeechMs) * time.Millisecond,
			MinSilence:              time.Duration(req.VAD.MinSilenceMs) * time.Millisecond,
			SilenceTimeout:          time.Duration(req.VAD.SilenceTimeoutMs) * time.Millisecond,
			RequireSpeechForTimeout: req.VAD.RequireSpeechForTimeout,
			PreRoll:                 time.Duration(req.VAD.PreRollMs) * time.Millisecond,
			TrimSilence:             req.VAD.TrimSilence,
		}
	}

	var sendMu sync.Mutex
	safeSend := func(p StreamPart) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return send(p)
	}

	opts := Options{
		DeviceID:      req.DeviceID,
		SystemAudio:   req.SystemAudio,
		Format:        Format{SampleRate: req.SampleRate, Channels: req.Channels},
		FrameDuration: time.Duration(req.FrameMs) * time.Millisecond,
		Gain:          req.Gain,
		Muted:         req.Muted,
		HighPass:      req.HighPass,
		VAD:           vadOpts,
		Backend:       s.backend(),
		OnSpeechStart: func(at time.Duration) {
			_ = safeSend(StreamPart{Type: "speech-start", PositionMs: at.Milliseconds(), Speaking: true})
		},
		OnSpeechEnd: func(at, dur time.Duration) {
			_ = safeSend(StreamPart{Type: "speech-end", PositionMs: at.Milliseconds(), DurationMs: dur.Milliseconds()})
		},
	}

	rec, err := Open(opts)
	if err != nil {
		if wavFile != nil {
			_ = wavFile.Close()
			_ = os.Remove(filePath)
		}
		return CaptureOutcome{Code: classifyError(err), Message: err.Error()}
	}
	defer rec.Close()

	s.mu.Lock()
	sess.rec = rec
	s.mu.Unlock()

	if wavFile != nil {
		enc := WAVPCM16
		switch req.WAVEncoding {
		case "pcm24":
			enc = WAVPCM24
		case "float32":
			enc = WAVFloat32
		}
		ww, err := NewWAVWriter(wavFile, rec.Format(), enc)
		if err != nil {
			_ = wavFile.Close()
			_ = os.Remove(filePath)
			return CaptureOutcome{Code: "io", Message: err.Error()}
		}
		wavWriter = ww
	}

	if err := rec.Start(); err != nil {
		if wavFile != nil {
			_ = wavFile.Close()
			_ = os.Remove(filePath)
		}
		return CaptureOutcome{Code: classifyError(err), Message: err.Error()}
	}

	f := rec.Format()
	if err := safeSend(StreamPart{Type: "ready", ID: id, Format: &f}); err != nil {
		_ = rec.Stop()
		if wavWriter != nil {
			_ = wavWriter.Close()
			_ = wavFile.Close()
		}
		return CaptureOutcome{}
	}

	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = rec.Stop()
		case <-stopWatch:
		}
	}()

	chunkSamples := max(256, f.FramesForDuration(opts.FrameDuration)*f.Channels)
	if opts.FrameDuration <= 0 {
		chunkSamples = max(256, f.FramesForDuration(defaultFrameDuration)*f.Channels)
	}
	fBuf := make([]float32, chunkSamples)
	pcmBuf := make([]byte, chunkSamples*2)

	var (
		totalFrames int64
		streamErr   error
	)
	for {
		n, rerr := rec.ReadFloat32(context.Background(), fBuf)
		if n > 0 {
			samples := fBuf[:n]
			totalFrames += int64(n / f.Channels)
			if wavWriter != nil {
				if werr := wavWriter.WriteFloat32(samples); werr != nil {
					streamErr = werr
					_ = rec.Stop()
					break
				}
			}
			lvl := ComputeLevel(samples)
			part := StreamPart{
				Level:      &lvl,
				PositionMs: rec.Duration().Milliseconds(),
				Speaking:   rec.Speaking(),
			}
			if req.StreamPCM {
				part.Type = "audio"
				bLen := Float32ToPCM16(pcmBuf, samples)
				part.PCM16 = base64.StdEncoding.EncodeToString(pcmBuf[:bLen])
			} else {
				part.Type = "level"
			}
			if serr := safeSend(part); serr != nil {
				_ = rec.Stop()
				break
			}
		}
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				streamErr = rerr
			}
			break
		}
	}
	close(stopWatch)

	var totalBytes int64
	if wavWriter != nil {
		if cerr := wavWriter.Close(); cerr != nil && streamErr == nil {
			streamErr = cerr
		}
		totalBytes = wavWriter.BytesWritten()
	}
	if wavFile != nil {
		if cerr := wavFile.Close(); cerr != nil && streamErr == nil {
			streamErr = cerr
		}
	}

	out := CaptureOutcome{
		FileName:         req.FileName,
		Format:           f,
		Frames:           totalFrames,
		Bytes:            totalBytes,
		DurationMs:       f.DurationForFrames(totalFrames).Milliseconds(),
		DroppedFrames:    rec.DroppedFrames(),
		StoppedBySilence: rec.StoppedBySilence(),
	}
	if streamErr != nil {
		out.Code = classifyError(streamErr)
		out.Message = streamErr.Error()
	}
	return out
}

func (s *pluginService) Control(ctx context.Context, req ControlRequest) error {
	page := mygo.CallerPage(ctx)
	s.mu.Lock()
	sess := s.sessions[req.ID]
	var rec *Recorder
	if sess != nil && sess.page == page {
		rec = sess.rec
	}
	s.mu.Unlock()
	if rec == nil {
		return fmt.Errorf("audiocapture: unknown session %q", req.ID)
	}
	switch req.Action {
	case "pause":
		return rec.Pause()
	case "resume":
		return rec.Resume()
	case "stop":
		return rec.Stop()
	case "mute":
		rec.SetMuted(true)
		return nil
	case "unmute":
		rec.SetMuted(false)
		return nil
	case "gain":
		rec.SetGain(req.Gain)
		return nil
	default:
		return fmt.Errorf("audiocapture: unknown control action %q", req.Action)
	}
}

func (s *pluginService) shutdown() {
	s.mu.Lock()
	list := make([]*Recorder, 0, len(s.sessions))
	for _, sess := range s.sessions {
		if sess.rec != nil {
			list = append(list, sess.rec)
		}
	}
	s.mu.Unlock()
	for _, rec := range list {
		_ = rec.Close()
	}
}

func validFileName(name string) bool {
	if name == "" || name == "." || name == ".." || len(name) > 255 {
		return false
	}
	if !utf8.ValidString(name) {
		return false
	}
	if strings.ContainsAny(name, `/\:`+"\x00") {
		return false
	}
	return filepath.Base(name) == name
}

func randomSessionID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func classifyError(err error) string {
	switch {
	case errors.Is(err, ErrPermissionDenied):
		return "permission-denied"
	case errors.Is(err, ErrNoDevice):
		return "no-device"
	case errors.Is(err, ErrDeviceNotFound):
		return "device-not-found"
	case errors.Is(err, errors.ErrUnsupported):
		return "unsupported"
	default:
		return "io"
	}
}
