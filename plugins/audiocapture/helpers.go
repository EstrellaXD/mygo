package audiocapture

import (
	"context"
	"errors"
	"io"
	"os"

	"github.com/egoist/mygo/audio"
)

// RecordToWAV records audio until ctx is canceled (or VADOptions.SilenceTimeout
// triggers) and streams it straight to path as a standard WAV file with
// constant memory usage. The optional encoding defaults to [WAVPCM16].
//
// When ctx is canceled, RecordToWAV cleanly flushes all buffered samples and
// finalizes the WAV RIFF header, returning nil error (not context.Canceled) so
// callers can treat timeout/cancellation as normal stop signals.
func RecordToWAV(ctx context.Context, path string, opts Options, encoding ...WAVEncoding) (Result, error) {
	enc := WAVPCM16
	if len(encoding) > 0 {
		enc = encoding[0]
	}
	f, err := os.Create(path)
	if err != nil {
		return Result{}, err
	}
	res, recErr := RecordToWriter(ctx, f, opts, enc)
	closeErr := f.Close()
	if recErr != nil {
		_ = os.Remove(path)
		return Result{}, recErr
	}
	if closeErr != nil {
		return Result{}, closeErr
	}
	res.Path = path
	return res, nil
}

// RecordToWriter records audio until ctx is canceled (or VADOptions.SilenceTimeout
// triggers) and streams it into w as a WAV file.
func RecordToWriter(ctx context.Context, w io.WriteSeeker, opts Options, encoding ...WAVEncoding) (Result, error) {
	enc := WAVPCM16
	if len(encoding) > 0 {
		enc = encoding[0]
	}
	rec, err := Open(opts)
	if err != nil {
		return Result{}, err
	}
	defer rec.Close()

	ww, err := NewWAVWriter(w, rec.Format(), enc)
	if err != nil {
		return Result{}, err
	}

	if err := rec.Start(); err != nil {
		return Result{}, err
	}

	// Stop the recorder when ctx finishes so the read loop below drains any
	// remaining buffered samples cleanly until io.EOF.
	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = rec.Stop()
		case <-stopWatch:
		}
	}()

	buf := make([]float32, max(1024, rec.Format().FramesForDuration(opts.FrameDuration)*rec.Format().Channels))
	var writeErr error
	for {
		n, rerr := rec.ReadFloat32(context.Background(), buf)
		if n > 0 {
			if werr := ww.WriteFloat32(buf[:n]); werr != nil {
				writeErr = werr
				_ = rec.Stop()
				break
			}
		}
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				writeErr = rerr
			}
			break
		}
	}
	close(stopWatch)

	if cerr := ww.Close(); cerr != nil && writeErr == nil {
		writeErr = cerr
	}
	if writeErr != nil {
		return Result{}, writeErr
	}
	return Result{
		Format:           rec.Format(),
		Frames:           ww.FramesWritten(),
		Bytes:            ww.BytesWritten(),
		Duration:         ww.Duration(),
		DroppedFrames:    rec.DroppedFrames(),
		StoppedBySilence: rec.StoppedBySilence(),
	}, nil
}

// RecordToSound records audio into memory until ctx is canceled (or
// VADOptions.SilenceTimeout triggers) and returns an [*audio.Sound] ready for
// immediate playback via sound.Play() or export via sound.WriteWAV().
func RecordToSound(ctx context.Context, opts Options) (*audio.Sound, error) {
	rec, err := Open(opts)
	if err != nil {
		return nil, err
	}
	defer rec.Close()

	if err := rec.Start(); err != nil {
		return nil, err
	}

	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = rec.Stop()
		case <-stopWatch:
		}
	}()

	f := rec.Format()
	buf := make([]float32, max(1024, f.SampleRate/20*f.Channels))
	samples := make([]float32, 0, f.SampleRate*f.Channels)
	var readErr error
	for {
		n, rerr := rec.ReadFloat32(context.Background(), buf)
		if n > 0 {
			samples = append(samples, buf[:n]...)
		}
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				readErr = rerr
			}
			break
		}
	}
	close(stopWatch)
	if readErr != nil {
		return nil, readErr
	}
	return audio.NewSound(f.SampleRate, f.Channels, samples), nil
}
