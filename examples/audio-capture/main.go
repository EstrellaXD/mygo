// Audio Capture demonstrates plugins/audiocapture in a native UI app:
// device selection (microphone & system audio loopback), format presets,
// live VU meter & scrolling waveform, Voice Activity Detection (VAD),
// mute/pause/resume controls, streaming WAV recording, and instant playback.
//
//	go run ./examples/audio-capture
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/audio"
	"github.com/egoist/mygo/plugins/audiocapture"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

type presetChoice struct {
	name   string
	format audiocapture.Format
}

var presets = []presetChoice{
	{name: "Speech (16 kHz Mono)", format: audiocapture.PresetSpeech},
	{name: "Voice (24 kHz Mono)", format: audiocapture.PresetVoice},
	{name: "Studio (48 kHz Stereo)", format: audiocapture.PresetStudio},
}

type uiState struct {
	recording bool
	paused    bool
	muted     bool
	speaking  bool
	level     audiocapture.Level
	peakTick  int
	duration  time.Duration
	lastFile  string
	status    string
	errText   string
}

type appModel struct {
	backend audiocapture.Backend
	devices []audiocapture.Device
	devIdx  *ui.Signal[int]
	preIdx  *ui.Signal[int]
	state   *ui.Signal[uiState]

	mu      sync.Mutex
	peaks   []audio.Peak
	rec     *audiocapture.Recorder
	wavFile *os.File
	wav     *audiocapture.WAVWriter
	player  *audio.Player
	uiCtx   *ui.Context
	outDir  string
}

func newModel(backend audiocapture.Backend, outDir string) *appModel {
	var devs []audiocapture.Device
	var errText string
	if backend != nil {
		d, err := backend.Devices()
		if err != nil {
			errText = err.Error()
		}
		devs = d
	} else {
		d, err := audiocapture.Devices()
		if err != nil {
			errText = err.Error()
		}
		devs = d
	}
	return &appModel{
		backend: backend,
		devices: devs,
		devIdx:  ui.NewSignal(0),
		preIdx:  ui.NewSignal(0),
		state:   ui.NewSignal(uiState{status: "Ready to record", errText: errText}),
		outDir:  outDir,
	}
}

var (
	rootStyle   = s.Of(s.Width(s.Fill), s.Height(s.Fill), s.Padding(20), s.Gap(14))
	titleStyle  = s.Of(s.FontSize(22), s.FontWeight(s.Bold))
	mutedStyle  = s.Of(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
	cardStyle   = s.Of(s.Padding(14), s.Gap(10), s.Radius(10), s.Background(s.Palette.Surface), s.BorderWidth(1), s.BorderColor(s.Palette.Border))
	rowStyle    = s.Of(s.Direction(s.Horizontal), s.Gap(8), s.Align(s.Center))
	labelStyle  = s.Of(s.FontSize(12), s.FontWeight(s.Bold), s.TextColor(s.Palette.TextMuted))
	meterTrack  = s.Of(s.Width(s.Fill), s.Height(10), s.Radius(5), s.Background(s.Palette.Border))
	waveBox     = s.Of(s.Width(s.Fill), s.Height(96), s.Radius(8), s.Background(s.Palette.Background), s.BorderWidth(1), s.BorderColor(s.Palette.Border))
)

func (m *appModel) view() {
	m.mu.Lock()
	m.uiCtx = ui.Current()
	m.mu.Unlock()

	ui.Column().Style(rootStyle).Children(func() {
		ui.Column().Style(s.Gap(4)).Children(func() {
			ui.Text("Audio Capture").Style(titleStyle)
			ui.Text("Zero-cgo native recording, live metering, VAD, and streaming WAV export.").Style(mutedStyle)
		})

		// Source & preset picker.
		ui.Column().Style(cardStyle).Children(func() {
			ui.Text("INPUT SOURCE").Style(labelStyle)
			ui.Row().Style(rowStyle).Children(func() {
				if len(m.devices) == 0 {
					ui.Text("No capture devices detected").Style(mutedStyle)
				} else {
					for i, dev := range m.devices {
						idx := i
						label := dev.Name
						if dev.Kind == audiocapture.KindSystem {
							label = "System: " + label
						}
						ui.Button(label).Key(fmt.Sprintf("dev-%d", i)).
							Disabled(func() bool { return m.state.Get().recording }).
							OnClick(func() { m.devIdx.Set(idx) })
					}
				}
			})

			ui.Text("FORMAT PRESET").Style(labelStyle)
			ui.Row().Style(rowStyle).Children(func() {
				for i, p := range presets {
					idx := i
					ui.Button(p.name).Key(fmt.Sprintf("preset-%d", i)).
						Disabled(func() bool { return m.state.Get().recording }).
						OnClick(func() { m.preIdx.Set(idx) })
				}
			})
		})

		// Live meter & waveform.
		ui.Column().Style(cardStyle).Children(func() {
			ui.Row().Style(s.Of(s.Direction(s.Horizontal), s.Justify(s.SpaceBetween), s.Align(s.Center))).Children(func() {
				ui.Text(func() string {
					st := m.state.Get()
					return fmt.Sprintf("Duration: %s  |  RMS: %.1f dBFS  |  Peak: %.1f dBFS",
						st.duration.Truncate(100*time.Millisecond), st.level.RMSDB, st.level.PeakDB)
				}).Style(mutedStyle)

				ui.Text(func() string {
					st := m.state.Get()
					if !st.recording {
						return "IDLE"
					}
					if st.paused {
						return "PAUSED"
					}
					if st.speaking {
						return "SPEAKING"
					}
					return "LISTENING"
				}).Style(s.Dynamic(func() s.Attr {
					st := m.state.Get()
					col := s.Palette.TextMuted
					if st.speaking {
						col = s.Palette.Success
					} else if st.recording && !st.paused {
						col = s.Palette.Accent
					}
					return s.Of(s.FontSize(12), s.FontWeight(s.Bold), s.TextColor(col))
				}))
			})

			// VU level bar.
			ui.Box().Style(meterTrack).Draw(func(p *ui.Painter, bounds ui.Rect) {
				lvl := m.state.Get().level
				frac := min(1, max(0, (lvl.RMSDB+60)/60))
				col := s.RGBA(59, 130, 246, 255)
				if lvl.Clipped {
					col = s.RGBA(239, 68, 68, 255)
				} else if lvl.RMSDB > -18 {
					col = s.RGBA(34, 197, 94, 255)
				}
				if w := bounds.W * frac; w > 0 {
					p.Fill(ui.Rect{X: bounds.X, Y: bounds.Y, W: w, H: bounds.H}, col, 5)
				}
			})

			// Live scrolling waveform canvas.
			ui.Box().Style(waveBox).Draw(func(p *ui.Painter, bounds ui.Rect) {
				_ = m.state.Get().peakTick
				m.mu.Lock()
				peaks := m.peaks
				m.mu.Unlock()
				if len(peaks) == 0 {
					return
				}
				midY := bounds.Y + bounds.H/2
				barW := bounds.W / float32(len(peaks))
				if barW < 1 {
					barW = 1
				}
				for i, pk := range peaks {
					amp := max(pk.Max, -pk.Min)
					h := max(2, amp*(bounds.H-8))
					x := bounds.X + float32(i)*barW
					p.Fill(ui.Rect{X: x, Y: midY - h/2, W: max(1, barW-1), H: h}, s.RGBA(59, 130, 246, 220), 1)
				}
			})
		})

		// Transport controls.
		ui.Row().Style(rowStyle).Children(func() {
			ui.PrimaryButton(func() string {
				if m.state.Get().recording {
					return "Stop"
				}
				return "Record"
			}).Key("toggle-record").OnClick(func() {
				if m.state.Get().recording {
					m.stop()
				} else {
					m.start()
				}
			})

			ui.Button(func() string {
				if m.state.Get().paused {
					return "Resume"
				}
				return "Pause"
			}).Key("toggle-pause").
				Disabled(func() bool { return !m.state.Get().recording }).
				OnClick(m.togglePause)

			ui.Button(func() string {
				if m.state.Get().muted {
					return "Unmute"
				}
				return "Mute"
			}).Key("toggle-mute").
				Disabled(func() bool { return !m.state.Get().recording }).
				OnClick(m.toggleMute)

			ui.Button("Play Recording").Key("play").
				Disabled(func() bool {
					st := m.state.Get()
					return st.recording || st.lastFile == ""
				}).
				OnClick(m.playLast)
		})

		ui.Text(func() string {
			st := m.state.Get()
			if st.errText != "" {
				return "Error: " + st.errText
			}
			return st.status
		}).Style(s.Dynamic(func() s.Attr {
			if m.state.Get().errText != "" {
				return s.Of(s.FontSize(13), s.TextColor(s.Palette.Danger))
			}
			return mutedStyle
		}))
	})
}

func (m *appModel) postUpdate(fn func(uiState) uiState) {
	m.mu.Lock()
	ctx := m.uiCtx
	m.mu.Unlock()
	if ctx != nil {
		ctx.Post(func() { m.state.Update(fn) })
	} else {
		m.state.Update(fn)
	}
}

func (m *appModel) start() {
	m.mu.Lock()
	if m.rec != nil {
		m.mu.Unlock()
		return
	}
	devIdx := m.devIdx.Get()
	preIdx := m.preIdx.Get()
	var dev audiocapture.Device
	if devIdx >= 0 && devIdx < len(m.devices) {
		dev = m.devices[devIdx]
	}
	preset := presets[preIdx]
	dir := m.outDir
	if dir == "" {
		dir = os.TempDir()
	}
	outPath := filepath.Join(dir, fmt.Sprintf("mygo-capture-%d.wav", time.Now().Unix()))
	f, err := os.Create(outPath)
	if err != nil {
		m.mu.Unlock()
		m.state.Update(func(st uiState) uiState { st.errText = err.Error(); return st })
		return
	}
	ww, err := audiocapture.NewWAVWriter(f, preset.format, audiocapture.WAVPCM16)
	if err != nil {
		_ = f.Close()
		m.mu.Unlock()
		m.state.Update(func(st uiState) uiState { st.errText = err.Error(); return st })
		return
	}

	opts := audiocapture.Options{
		DeviceID:      dev.ID,
		SystemAudio:   dev.Kind == audiocapture.KindSystem,
		Format:        preset.format,
		FrameDuration: 20 * time.Millisecond,
		HighPass:      true,
		WaveformBins:  96,
		Backend:       m.backend,
		VAD: &audiocapture.VADOptions{
			ThresholdDB:        -38,
			AdaptiveNoiseFloor: true,
		},
	}
	rec, err := audiocapture.Open(opts)
	if err != nil {
		_ = ww.Close()
		_ = f.Close()
		m.mu.Unlock()
		m.state.Update(func(st uiState) uiState { st.errText = err.Error(); return st })
		return
	}
	if err := rec.Start(); err != nil {
		_ = rec.Close()
		_ = ww.Close()
		_ = f.Close()
		m.mu.Unlock()
		m.state.Update(func(st uiState) uiState { st.errText = err.Error(); return st })
		return
	}

	m.rec = rec
	m.wavFile = f
	m.wav = ww
	m.mu.Unlock()

	m.state.Update(func(st uiState) uiState {
		st.recording = true
		st.paused = false
		st.muted = false
		st.errText = ""
		st.status = "Recording to " + filepath.Base(outPath)
		return st
	})

	// Background consumer streams captured float32 samples into WAVWriter and
	// pushes live meter/waveform snapshots to UI at ~30 fps.
	go func() {
		buf := make([]float32, max(1024, preset.format.SampleRate/20*preset.format.Channels))
		var peakScratch []audio.Peak
		lastUI := time.Now()
		for {
			n, rerr := rec.ReadFloat32(context.Background(), buf)
			if n > 0 {
				_ = ww.WriteFloat32(buf[:n])
				if time.Since(lastUI) >= 33*time.Millisecond {
					lastUI = time.Now()
					lvl := rec.Level()
					peaks := append([]audio.Peak(nil), rec.Peaks(peakScratch)...)
					dur := rec.Duration()
					spk := rec.Speaking()
					m.mu.Lock()
					m.peaks = peaks
					m.mu.Unlock()
					m.postUpdate(func(st uiState) uiState {
						st.level = lvl
						st.peakTick++
						st.duration = dur
						st.speaking = spk
						return st
					})
				}
			}
			if rerr != nil {
				if !errors.Is(rerr, io.EOF) {
					m.postUpdate(func(st uiState) uiState { st.errText = rerr.Error(); return st })
				}
				break
			}
		}
		_ = ww.Close()
		_ = f.Close()
		dur := ww.Duration()
		size := ww.BytesWritten()

		m.mu.Lock()
		if m.rec == rec {
			m.rec = nil
			m.wav = nil
			m.wavFile = nil
		}
		m.mu.Unlock()

		m.postUpdate(func(st uiState) uiState {
			st.recording = false
			st.paused = false
			st.speaking = false
			st.duration = dur
			st.lastFile = outPath
			st.status = fmt.Sprintf("Saved %s (%s, %d KB)", filepath.Base(outPath), dur.Truncate(10*time.Millisecond), size/1024)
			return st
		})
	}()
}

func (m *appModel) stop() {
	m.mu.Lock()
	rec := m.rec
	m.mu.Unlock()
	if rec != nil {
		go rec.Close()
	}
}

func (m *appModel) togglePause() {
	m.mu.Lock()
	rec := m.rec
	m.mu.Unlock()
	if rec == nil {
		return
	}
	if rec.State() == audiocapture.StatePaused {
		_ = rec.Resume()
		m.state.Update(func(st uiState) uiState { st.paused = false; return st })
	} else {
		_ = rec.Pause()
		m.state.Update(func(st uiState) uiState { st.paused = true; return st })
	}
}

func (m *appModel) toggleMute() {
	m.mu.Lock()
	rec := m.rec
	m.mu.Unlock()
	if rec == nil {
		return
	}
	next := !rec.Muted()
	rec.SetMuted(next)
	m.state.Update(func(st uiState) uiState { st.muted = next; return st })
}

func (m *appModel) playLast() {
	path := m.state.Get().lastFile
	if path == "" {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		m.state.Update(func(st uiState) uiState { st.errText = err.Error(); return st })
		return
	}
	p, err := audio.OpenStream(f)
	if err != nil {
		_ = f.Close()
		m.state.Update(func(st uiState) uiState { st.errText = err.Error(); return st })
		return
	}
	m.mu.Lock()
	if m.player != nil {
		m.player.Close()
	}
	m.player = p
	m.mu.Unlock()
	p.Play()
}

func main() {
	m := newModel(nil, os.TempDir())
	mygo.App.WhenReady(func() {
		win := mygo.NewWindow(mygo.WindowOptions{
			Title:   "MyGo Audio Capture",
			Width:   680,
			Height:  480,
			Content: ui.View(m.view),
		})
		win.OnClosed(m.stop)
		win.Show()
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}
