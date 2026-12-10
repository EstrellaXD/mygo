package audiocapture

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

func TestPluginServiceDevicesAndFileSecurity(t *testing.T) {
	dir := t.TempDir()
	fb := NewToneBackend(440, 0.5, PresetSpeech, 1600, false) // 100 ms
	svc := &pluginService{
		opts: PluginOptions{
			Directory:          dir,
			MaxSessionsPerPage: 2,
			Backend:            fb,
		},
		sessions: make(map[string]*pluginSession),
	}

	devs, err := svc.Devices()
	if err != nil || len(devs) != 1 || devs[0].ID != "fake-tone" {
		t.Fatalf("Devices() = %+v, %v", devs, err)
	}

	// Reject path traversal filenames.
	for _, bad := range []string{"../escape.wav", "sub/file.wav", `sub\file.wav`, "..", "."} {
		if validFileName(bad) {
			t.Fatalf("validFileName(%q) = true, want false", bad)
		}
	}
	if !validFileName("voice-memo-01.wav") {
		t.Fatalf("validFileName(voice-memo-01.wav) = false, want true")
	}

	// Verify path traversal is rejected by startStream.
	page := new(int)
	outBad := svc.startStream(context.Background(), page, CaptureRequest{FileName: "../escape.wav"}, func(StreamPart) error { return nil })
	if outBad.Code != "invalid-file" {
		t.Fatalf("invalid filename code = %q, want invalid-file", outBad.Code)
	}

	// Verify Allow gate blocks denied requests.
	svcDeny := &pluginService{
		opts: PluginOptions{
			Directory: dir,
			Backend:   fb,
			Allow:     func(context.Context, CaptureRequest) bool { return false },
		},
		sessions: make(map[string]*pluginSession),
	}
	out := svcDeny.startStream(context.Background(), page, CaptureRequest{StreamPCM: true}, func(StreamPart) error { return nil })
	if out.Code != "denied" {
		t.Fatalf("denied outcome code = %q, want denied", out.Code)
	}
}

func TestPluginServiceStreamingAndWAV(t *testing.T) {
	dir := t.TempDir()
	fb := NewToneBackend(440, 0.5, PresetSpeech, 3200, false) // 200 ms
	svc := &pluginService{
		opts: PluginOptions{
			Directory:          dir,
			MaxSessionsPerPage: 4,
			Backend:            fb,
		},
		sessions: make(map[string]*pluginSession),
	}

	var parts []StreamPart
	page := new(int)
	out := svc.startStream(context.Background(), page, CaptureRequest{
		SampleRate: 16000,
		Channels:   1,
		FrameMs:    20,
		StreamPCM:  true,
		FileName:   "test.wav",
	}, func(p StreamPart) error {
		parts = append(parts, p)
		return nil
	})
	if out.Code != "" {
		t.Fatalf("unexpected error code %q: %s", out.Code, out.Message)
	}
	if out.Frames != 3200 || out.Bytes <= wavHeaderLen {
		t.Fatalf("unexpected outcome: %+v", out)
	}
	if len(parts) < 2 || parts[0].Type != "ready" {
		t.Fatalf("expected ready + audio parts, got %d parts", len(parts))
	}
	pcmBytes := 0
	for _, p := range parts[1:] {
		if p.Type == "audio" {
			raw, err := base64.StdEncoding.DecodeString(p.PCM16)
			if err != nil {
				t.Fatalf("invalid base64 pcm16: %v", err)
			}
			pcmBytes += len(raw)
		}
	}
	if pcmBytes != 3200*2 {
		t.Fatalf("streamed pcm16 bytes = %d, want %d", pcmBytes, 3200*2)
	}

	stat, err := os.Stat(filepath.Join(dir, "test.wav"))
	if err != nil || stat.Size() != out.Bytes {
		t.Fatalf("wav file stat = %v, %v (want size %d)", stat, err, out.Bytes)
	}
	if len(svc.sessions) != 0 {
		t.Fatalf("session leaked: %d remaining", len(svc.sessions))
	}
}
