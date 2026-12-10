//go:build linux && !android && (amd64 || arm64)

package audiocapture

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Linux captures audio through PulseAudio's simple API (which PipeWire serves
// seamlessly, including @DEFAULT_MONITOR@ for system audio loopback), falling
// back to ALSA (libasound.so.2) when PulseAudio is unavailable. Hot-path reads
// use cCaller for zero heap allocations.

type linuxBackend struct{}

func defaultBackend() Backend { return linuxBackend{} }

type paSampleSpec struct {
	format   int32
	rate     uint32
	channels uint8
}

type paBufferAttr struct {
	maxLength, tLength, preBuf, minReq, fragSize uint32
}

const (
	paStreamRecord            = 2
	paSampleFloat32LE         = 5
	sndPcmStreamCapture       = 1
	sndPcmFormatFloatLE       = 14
	sndPcmAccessRWInterleaved = 3

	linuxDefaultMicID     = "default"
	linuxDefaultMonitorID = "@DEFAULT_MONITOR@"
)

var (
	pulseOnce sync.Once
	pulseErr  error

	paSimpleNew  func(server, name *byte, dir int32, dev, stream *byte, spec *paSampleSpec, chmap, attr unsafe.Pointer, err *int32) uintptr
	paSimpleRead uintptr // hot path via cCaller
	paSimpleFree func(s uintptr)
	paStrerror   func(err int32) string

	alsaOnce sync.Once
	alsaErr  error

	sndPcmOpen          func(pcm *uintptr, name *byte, stream int32, mode int32) int32
	sndPcmSetParams     func(pcm uintptr, format, access int32, channels, rate uint32, softResample int32, latency uint32) int32
	sndPcmReadi         uintptr // hot path via cCaller
	sndPcmDrop          func(pcm uintptr) int32
	sndPcmRecover       func(pcm uintptr, err int32, silent int32) int32
	sndPcmClose         func(pcm uintptr) int32
	sndStrerror         func(err int32) string
	sndDeviceNameHint   func(card int32, iface *byte, hints *uintptr) int32
	sndDeviceNameGetH   func(hint unsafe.Pointer, id *byte) *byte
	sndDeviceNameFreeH  func(hints uintptr) int32
	libcFree            func(ptr unsafe.Pointer)
)

func loadPulse() error {
	pulseOnce.Do(func() {
		lib, err := purego.Dlopen("libpulse-simple.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			pulseErr = err
			return
		}
		purego.RegisterLibFunc(&paSimpleNew, lib, "pa_simple_new")
		paSimpleRead = cFunc(lib, "pa_simple_read")
		purego.RegisterLibFunc(&paSimpleFree, lib, "pa_simple_free")
		purego.RegisterLibFunc(&paStrerror, lib, "pa_strerror")
	})
	return pulseErr
}

func loadALSA() error {
	alsaOnce.Do(func() {
		lib, err := purego.Dlopen("libasound.so.2", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			alsaErr = err
			return
		}
		purego.RegisterLibFunc(&sndPcmOpen, lib, "snd_pcm_open")
		purego.RegisterLibFunc(&sndPcmSetParams, lib, "snd_pcm_set_params")
		sndPcmReadi = cFunc(lib, "snd_pcm_readi")
		purego.RegisterLibFunc(&sndPcmDrop, lib, "snd_pcm_drop")
		purego.RegisterLibFunc(&sndPcmRecover, lib, "snd_pcm_recover")
		purego.RegisterLibFunc(&sndPcmClose, lib, "snd_pcm_close")
		purego.RegisterLibFunc(&sndStrerror, lib, "snd_strerror")
		if sym, err := purego.Dlsym(lib, "snd_device_name_hint"); err == nil && sym != 0 {
			purego.RegisterFunc(&sndDeviceNameHint, sym)
			purego.RegisterLibFunc(&sndDeviceNameGetH, lib, "snd_device_name_get_hint")
			purego.RegisterLibFunc(&sndDeviceNameFreeH, lib, "snd_device_name_free_hint")
			purego.RegisterLibFunc(&libcFree, purego.RTLD_DEFAULT, "free")
		}
	})
	return alsaErr
}

func cstr(s string) *byte {
	b := append([]byte(s), 0)
	return &b[0]
}

func goCString(p *byte) string {
	if p == nil {
		return ""
	}
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return string(unsafe.Slice(p, n))
}

func appName() string {
	if exe, err := os.Executable(); err == nil {
		return filepath.Base(exe)
	}
	return "mygo"
}

func (linuxBackend) Devices() ([]Device, error) {
	var devs []Device
	hasPulse := loadPulse() == nil
	if hasPulse {
		devs = append(devs,
			Device{
				ID:         linuxDefaultMicID,
				Name:       "Default Microphone",
				Kind:       KindMicrophone,
				Channels:   2,
				SampleRate: 48000,
				IsDefault:  true,
			},
			Device{
				ID:         linuxDefaultMonitorID,
				Name:       "System Audio (Monitor)",
				Kind:       KindSystem,
				Channels:   2,
				SampleRate: 48000,
				IsDefault:  true,
			},
		)
	}
	if loadALSA() == nil && sndDeviceNameHint != nil {
		var hints uintptr
		if sndDeviceNameHint(-1, cstr("pcm"), &hints) == 0 && hints != 0 {
			defer sndDeviceNameFreeH(hints)
			for i := 0; ; i++ {
				slot := *(*unsafe.Pointer)(unsafe.Add(*(*unsafe.Pointer)(unsafe.Pointer(&hints)), i*int(unsafe.Sizeof(uintptr(0)))))
				if slot == nil {
					break
				}
				ioid := sndDeviceNameGetH(slot, cstr("IOID"))
				if ioid != nil {
					ioStr := goCString(ioid)
					libcFree(unsafe.Pointer(ioid))
					if ioStr == "Output" {
						continue
					}
				}
				namePtr := sndDeviceNameGetH(slot, cstr("NAME"))
				if namePtr == nil {
					continue
				}
				id := goCString(namePtr)
				libcFree(unsafe.Pointer(namePtr))
				if id == "" || id == "null" || (hasPulse && id == "default") {
					continue
				}
				desc := id
				if descPtr := sndDeviceNameGetH(slot, cstr("DESC")); descPtr != nil {
					if d := strings.ReplaceAll(goCString(descPtr), "\n", " - "); d != "" {
						desc = d
					}
					libcFree(unsafe.Pointer(descPtr))
				}
				devs = append(devs, Device{
					ID:         "alsa:" + id,
					Name:       desc,
					Kind:       KindMicrophone,
					Channels:   2,
					SampleRate: 48000,
					IsDefault:  !hasPulse && id == "default",
				})
			}
		}
	}
	if len(devs) == 0 {
		return nil, ErrNoDevice
	}
	return devs, nil
}

func (linuxBackend) Open(req StreamRequest) (Stream, error) {
	if strings.HasPrefix(req.DeviceID, "alsa:") {
		return openALSACapture(strings.TrimPrefix(req.DeviceID, "alsa:"), req)
	}
	dev := req.DeviceID
	if req.SystemAudio || dev == "system" {
		dev = linuxDefaultMonitorID
	} else if dev == linuxDefaultMicID {
		dev = ""
	}
	s, perr := openPulseCapture(dev, req)
	if perr == nil {
		return s, nil
	}
	if req.SystemAudio {
		return nil, perr
	}
	alsaDev := "default"
	if req.DeviceID != "" && req.DeviceID != linuxDefaultMicID {
		alsaDev = req.DeviceID
	}
	s, aerr := openALSACapture(alsaDev, req)
	if aerr == nil {
		return s, nil
	}
	return nil, errors.Join(perr, aerr)
}

type pulseCaptureStream struct {
	format   Format
	s        uintptr
	code     int32
	c        cCaller
	mu       sync.Mutex
	closed   bool
	readers  int
	disposed bool
}

func openPulseCapture(dev string, req StreamRequest) (Stream, error) {
	if err := loadPulse(); err != nil {
		return nil, err
	}
	f := req.Format
	spec := paSampleSpec{
		format:   paSampleFloat32LE,
		rate:     uint32(f.SampleRate),
		channels: uint8(f.Channels),
	}
	fragFrames := max(64, f.FramesForDuration(req.FrameDuration))
	attr := paBufferAttr{
		maxLength: ^uint32(0),
		tLength:   ^uint32(0),
		preBuf:    ^uint32(0),
		minReq:    ^uint32(0),
		fragSize:  uint32(fragFrames * f.Channels * 4),
	}
	var devPtr *byte
	if dev != "" {
		devPtr = cstr(dev)
	}
	var code int32
	name := appName()
	handle := paSimpleNew(nil, cstr(name), paStreamRecord, devPtr, cstr("capture"), &spec, nil, unsafe.Pointer(&attr), &code)
	if handle == 0 {
		return nil, fmt.Errorf("audiocapture: PulseAudio: %s", paStrerror(code))
	}
	return &pulseCaptureStream{format: f, s: handle}, nil
}

func (p *pulseCaptureStream) Format() Format { return p.format }

func (p *pulseCaptureStream) Read(dst []float32) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return 0, io.EOF
	}
	p.readers++
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		p.readers--
		shouldFree := p.closed && p.readers == 0 && !p.disposed
		if shouldFree {
			p.disposed = true
		}
		p.mu.Unlock()
		if shouldFree && p.s != 0 {
			paSimpleFree(p.s)
			p.s = 0
		}
	}()

	r := int32(p.c.call(paSimpleRead, p.s, uintptr(unsafe.Pointer(&dst[0])), uintptr(len(dst)*4), uintptr(unsafe.Pointer(&p.code))))
	runtime.KeepAlive(dst)
	if r < 0 {
		p.mu.Lock()
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return 0, io.EOF
		}
		return 0, fmt.Errorf("audiocapture: PulseAudio: %s", paStrerror(p.code))
	}
	return len(dst), nil
}

func (p *pulseCaptureStream) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	shouldFree := p.readers == 0 && !p.disposed
	if shouldFree {
		p.disposed = true
	}
	p.mu.Unlock()

	if shouldFree && p.s != 0 {
		paSimpleFree(p.s)
		p.s = 0
	}
	return nil
}

type alsaCaptureStream struct {
	format   Format
	pcm      uintptr
	c        cCaller
	mu       sync.Mutex
	closed   bool
	readers  int
	disposed bool
}

func openALSACapture(dev string, req StreamRequest) (Stream, error) {
	if err := loadALSA(); err != nil {
		return nil, err
	}
	f := req.Format
	var pcm uintptr
	if e := sndPcmOpen(&pcm, cstr(dev), sndPcmStreamCapture, 0); e < 0 {
		return nil, fmt.Errorf("audiocapture: ALSA: %s", sndStrerror(e))
	}
	latencyUs := uint32(max(req.FrameDuration.Microseconds()*2, 40000))
	if e := sndPcmSetParams(pcm, sndPcmFormatFloatLE, sndPcmAccessRWInterleaved, uint32(f.Channels), uint32(f.SampleRate), 1, latencyUs); e < 0 {
		sndPcmClose(pcm)
		return nil, fmt.Errorf("audiocapture: ALSA: %s", sndStrerror(e))
	}
	return &alsaCaptureStream{format: f, pcm: pcm}, nil
}

func (a *alsaCaptureStream) Format() Format { return a.format }

func (a *alsaCaptureStream) Read(dst []float32) (int, error) {
	ch := a.format.Channels
	frames := len(dst) / ch
	if frames == 0 {
		return 0, nil
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return 0, io.EOF
	}
	a.readers++
	a.mu.Unlock()

	defer func() {
		a.mu.Lock()
		a.readers--
		shouldFree := a.closed && a.readers == 0 && !a.disposed
		if shouldFree {
			a.disposed = true
		}
		a.mu.Unlock()
		if shouldFree && a.pcm != 0 {
			sndPcmClose(a.pcm)
			a.pcm = 0
		}
	}()

	for {
		n := int(a.c.call(sndPcmReadi, a.pcm, uintptr(unsafe.Pointer(&dst[0])), uintptr(frames)))
		runtime.KeepAlive(dst)
		if n < 0 {
			a.mu.Lock()
			closed := a.closed
			a.mu.Unlock()
			if closed {
				return 0, io.EOF
			}
			if e := sndPcmRecover(a.pcm, int32(n), 1); e < 0 {
				return 0, fmt.Errorf("audiocapture: ALSA: %s", sndStrerror(e))
			}
			continue
		}
		return n * ch, nil
	}
}

func (a *alsaCaptureStream) Close() error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	pcm := a.pcm
	shouldFree := a.readers == 0 && !a.disposed
	if shouldFree {
		a.disposed = true
	}
	a.mu.Unlock()

	if pcm != 0 {
		sndPcmDrop(pcm)
	}
	if shouldFree && a.pcm != 0 {
		sndPcmClose(a.pcm)
		a.pcm = 0
	}
	return nil
}
