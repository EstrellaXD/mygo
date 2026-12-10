package audiocapture

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"time"
)

// WAVEncoding selects the sample encoding written by [WAVWriter] and [RecordToWAV].
type WAVEncoding int

const (
	// WAVPCM16 writes 16-bit signed integer PCM (the universal default).
	WAVPCM16 WAVEncoding = iota
	// WAVPCM24 writes 24-bit signed integer PCM (studio quality).
	WAVPCM24
	// WAVFloat32 writes 32-bit IEEE float PCM (lossless float32 capture).
	WAVFloat32
)

const wavHeaderLen = 44

// WAVWriter streams float32 audio samples into a standard RIFF/WAVE file with
// constant memory usage and zero allocations per WriteFloat32 call. Call Close
// when done to seek back and write the final RIFF and data chunk sizes.
type WAVWriter struct {
	mu          sync.Mutex
	w           io.WriteSeeker
	startOffset int64
	format      Format
	encoding    WAVEncoding
	bytesPerSmp int
	dataBytes   uint64
	frames      int64
	scratch     []byte
	closed      bool
}

// NewWAVWriter initializes a streaming WAV writer on w (such as an *os.File).
func NewWAVWriter(w io.WriteSeeker, format Format, encoding WAVEncoding) (*WAVWriter, error) {
	f, err := format.normalize()
	if err != nil {
		return nil, err
	}
	var bps int
	switch encoding {
	case WAVPCM16:
		bps = 2
	case WAVPCM24:
		bps = 3
	case WAVFloat32:
		bps = 4
	default:
		return nil, fmt.Errorf("audiocapture: unknown WAV encoding %d", encoding)
	}
	start, err := w.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, err
	}
	ww := &WAVWriter{
		w:           w,
		startOffset: start,
		format:      f,
		encoding:    encoding,
		bytesPerSmp: bps,
		scratch:     make([]byte, 4096*bps),
	}
	var hdr [wavHeaderLen]byte
	ww.buildHeader(&hdr, 0)
	if err := writeFull(w, hdr[:]); err != nil {
		return nil, err
	}
	return ww, nil
}

// WriteFloat32 encodes and appends interleaved float32 samples to the WAV stream.
// Safe from any goroutine. Zero allocations once warmed up.
func (ww *WAVWriter) WriteFloat32(samples []float32) error {
	ww.mu.Lock()
	defer ww.mu.Unlock()
	if ww.closed {
		return ErrClosed
	}
	ch := ww.format.Channels
	frames := len(samples) / ch
	if frames == 0 {
		return nil
	}
	samples = samples[:frames*ch]
	addBytes := uint64(len(samples)) * uint64(ww.bytesPerSmp)
	if ww.dataBytes+addBytes > math.MaxUint32-(wavHeaderLen-8) {
		return errors.New("audiocapture: WAV file exceeds 4 GB RIFF limit")
	}

	const chunkSamples = 4096
	for off := 0; off < len(samples); off += chunkSamples {
		end := min(off+chunkSamples, len(samples))
		sub := samples[off:end]
		need := len(sub) * ww.bytesPerSmp
		if cap(ww.scratch) < need {
			ww.scratch = make([]byte, need)
		}
		buf := ww.scratch[:need]
		switch ww.encoding {
		case WAVPCM16:
			Float32ToPCM16(buf, sub)
		case WAVPCM24:
			Float32ToPCM24(buf, sub)
		case WAVFloat32:
			for i, v := range sub {
				if v != v {
					v = 0
				}
				binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(v))
			}
		}
		if err := writeFull(ww.w, buf); err != nil {
			return err
		}
		ww.dataBytes += uint64(len(buf))
		ww.frames += int64(len(sub) / ch)
	}
	return nil
}

// Close seeks back to the beginning of the WAV header and writes the final
// chunk lengths. Close does not close the underlying io.WriteSeeker.
func (ww *WAVWriter) Close() error {
	ww.mu.Lock()
	defer ww.mu.Unlock()
	if ww.closed {
		return nil
	}
	ww.closed = true
	if _, err := ww.w.Seek(ww.startOffset, io.SeekStart); err != nil {
		return err
	}
	var hdr [wavHeaderLen]byte
	ww.buildHeader(&hdr, uint32(ww.dataBytes))
	if err := writeFull(ww.w, hdr[:]); err != nil {
		return err
	}
	_, err := ww.w.Seek(ww.startOffset+wavHeaderLen+int64(ww.dataBytes), io.SeekStart)
	return err
}

// FramesWritten returns the total number of audio frames written so far.
func (ww *WAVWriter) FramesWritten() int64 {
	ww.mu.Lock()
	defer ww.mu.Unlock()
	return ww.frames
}

// BytesWritten returns the total WAV size in bytes (header + PCM payload).
func (ww *WAVWriter) BytesWritten() int64 {
	ww.mu.Lock()
	defer ww.mu.Unlock()
	return wavHeaderLen + int64(ww.dataBytes)
}

// Duration returns the duration of audio written so far.
func (ww *WAVWriter) Duration() time.Duration {
	ww.mu.Lock()
	defer ww.mu.Unlock()
	return ww.format.DurationForFrames(ww.frames)
}

func (ww *WAVWriter) buildHeader(h *[wavHeaderLen]byte, dataSize uint32) {
	le := binary.LittleEndian
	formatTag := uint16(1) // PCM
	if ww.encoding == WAVFloat32 {
		formatTag = 3 // IEEE float
	}
	blockAlign := uint16(ww.format.Channels * ww.bytesPerSmp)
	byteRate := uint32(ww.format.SampleRate) * uint32(blockAlign)
	bits := uint16(ww.bytesPerSmp * 8)

	copy(h[0:4], "RIFF")
	le.PutUint32(h[4:8], wavHeaderLen-8+dataSize)
	copy(h[8:12], "WAVE")
	copy(h[12:16], "fmt ")
	le.PutUint32(h[16:20], 16)
	le.PutUint16(h[20:22], formatTag)
	le.PutUint16(h[22:24], uint16(ww.format.Channels))
	le.PutUint32(h[24:28], uint32(ww.format.SampleRate))
	le.PutUint32(h[28:32], byteRate)
	le.PutUint16(h[32:34], blockAlign)
	le.PutUint16(h[34:36], bits)
	copy(h[36:40], "data")
	le.PutUint32(h[40:44], dataSize)
}

func writeFull(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		b = b[n:]
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}
