package main

import (
	"testing"

	"github.com/egoist/mygo/plugins/audiocapture"
	"github.com/egoist/mygo/ui"
)

func TestAudioCaptureUI(t *testing.T) {
	fb := audiocapture.NewToneBackend(440, 0.5, audiocapture.PresetSpeech, 3200, false)
	m := newModel(fb, t.TempDir())
	tt := ui.NewTester(m.view, 680, 480)

	for _, want := range []string{"Audio Capture", "Fake Tone Generator", "Speech (16 kHz Mono)", "Record", "Ready to record"} {
		if _, ok := tt.Find(want); !ok {
			t.Errorf("missing expected UI text %q", want)
		}
	}
	if u := tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked signals: %v", u)
	}
}
