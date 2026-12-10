//go:build ios || android

package audiocapture

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"sync/atomic"

	"github.com/egoist/mygo"
)

// Phones capture audio through the plugin's native code (AVAudioEngine on iOS,
// AudioRecord on Android), reached via mygo.Native("audiocapture").

const mobilePluginID = "audiocapture"

type mobileBackend struct{}

func defaultBackend() Backend { return mobileBackend{} }

func mapNativeError(err error) error {
	var n *mygo.NativeError
	if errors.As(err, &n) {
		switch n.Code {
		case "PermissionDenied":
			return ErrPermissionDenied
		case "NoDevice":
			return ErrNoDevice
		case "Unsupported":
			return errors.ErrUnsupported
		}
	}
	return err
}

func (mobileBackend) Devices() ([]Device, error) {
	var r struct {
		Devices []Device `json:"devices"`
	}
	if err := mygo.Native(mobilePluginID).Call(context.Background(), "devices", nil, &r); err != nil {
		return nil, mapNativeError(err)
	}
	return r.Devices, nil
}

type mobileCaptureStream struct {
	id       string
	format   Format
	off      func()
	chunks   chan []float32
	left     []float32
	closed   atomic.Bool
	closedCh chan struct{}
	once     sync.Once
}

func (mobileBackend) Open(req StreamRequest) (Stream, error) {
	if req.SystemAudio {
		return nil, errors.ErrUnsupported
	}
	p := mygo.Native(mobilePluginID)
	s := &mobileCaptureStream{
		format:   req.Format,
		chunks:   make(chan []float32, 32),
		closedCh: make(chan struct{}),
	}

	// Register listener before starting so initial samples are not missed.
	var sessionID atomic.Value
	s.off = p.On("samples", func(data []byte) {
		var ev struct {
			ID    string `json:"id"`
			PCM16 string `json:"pcm16"`
		}
		if json.Unmarshal(data, &ev) != nil || ev.PCM16 == "" {
			return
		}
		if cur, ok := sessionID.Load().(string); ok && cur != "" && ev.ID != cur {
			return
		}
		raw, err := base64.StdEncoding.DecodeString(ev.PCM16)
		if err != nil || len(raw) < 2 {
			return
		}
		floats := make([]float32, len(raw)/2)
		PCM16ToFloat32(floats, raw)
		select {
		case s.chunks <- floats:
		default:
		}
	})

	var res struct {
		ID         string `json:"id"`
		SampleRate int    `json:"sampleRate"`
		Channels   int    `json:"channels"`
	}
	args := map[string]any{
		"deviceId":   req.DeviceID,
		"sampleRate": req.Format.SampleRate,
		"channels":   req.Format.Channels,
		"frameMs":    int(req.FrameDuration.Milliseconds()),
	}
	if err := p.Call(context.Background(), "start", args, &res); err != nil {
		s.off()
		return nil, mapNativeError(err)
	}
	s.id = res.ID
	sessionID.Store(res.ID)
	if res.SampleRate > 0 {
		s.format.SampleRate = res.SampleRate
	}
	if res.Channels == 1 || res.Channels == 2 {
		s.format.Channels = res.Channels
	}
	return s, nil
}

func (s *mobileCaptureStream) Format() Format { return s.format }

func (s *mobileCaptureStream) Read(dst []float32) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	if len(s.left) > 0 {
		n := copy(dst, s.left)
		s.left = s.left[n:]
		return n, nil
	}
	select {
	case <-s.closedCh:
		return 0, io.EOF
	case chunk := <-s.chunks:
		n := copy(dst, chunk)
		if n < len(chunk) {
			s.left = chunk[n:]
		}
		return n, nil
	}
}

func (s *mobileCaptureStream) Close() error {
	s.once.Do(func() {
		s.closed.Store(true)
		close(s.closedCh)
		if s.off != nil {
			s.off()
		}
		go mygo.Native(mobilePluginID).Call(context.Background(), "stop", map[string]any{"id": s.id}, nil)
	})
	return nil
}
