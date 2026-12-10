//go:build windows && (amd64 || arm64)

package audiocapture

import (
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// Windows captures audio via WASAPI in shared mode (no cgo):
//   - Microphones: eCapture endpoint with AUDCLNT_STREAMFLAGS_EVENTCALLBACK +
//     AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM + AUDCLNT_STREAMFLAGS_SRC_DEFAULT_QUALITY.
//   - System Audio (loopback): eRender endpoint with AUDCLNT_STREAMFLAGS_LOOPBACK.
//
// Hot-path calls use syscall.SyscallN directly on COM vtable entries for zero
// heap allocations.

type windowsBackend struct{}

func defaultBackend() Backend { return windowsBackend{} }

type guid struct {
	data1 uint32
	data2 uint16
	data3 uint16
	data4 [8]byte
}

type propertyKey struct {
	fmtid guid
	pid   uint32
}

type propVariant struct {
	vt   uint16
	res1 uint16
	res2 uint16
	res3 uint16
	val  uintptr
	val2 uintptr
}

type waveFormatEx struct {
	formatTag      uint16
	channels       uint16
	samplesPerSec  uint32
	avgBytesPerSec uint32
	blockAlign     uint16
	bitsPerSample  uint16
	cbSize         uint16
}

type waveFormatExtensible struct {
	formatTag      uint16
	channels       uint16
	samplesPerSec  uint32
	avgBytesPerSec uint32
	blockAlign     uint16
	bitsPerSample  uint16
	size           uint16
	validBits      uint16
	channelMask    uint32
	subFormat      guid
}

var (
	clsidMMDeviceEnumerator  = guid{0xbcde0395, 0xe52f, 0x467c, [8]byte{0x8e, 0x3d, 0xc4, 0x57, 0x92, 0x91, 0x69, 0x2e}}
	iidIMMDeviceEnumerator   = guid{0xa95664d2, 0x9614, 0x4f35, [8]byte{0xa7, 0x46, 0xde, 0x8d, 0xb6, 0x36, 0x17, 0xe6}}
	iidIAudioClient          = guid{0x1cb9ad4c, 0xdbfa, 0x4c32, [8]byte{0xb1, 0x78, 0xc2, 0xf5, 0x68, 0xa7, 0x03, 0xb2}}
	iidIAudioCaptureClient   = guid{0xc8adbd64, 0xe71e, 0x48a0, [8]byte{0xa4, 0xde, 0x18, 0x5c, 0x39, 0x5c, 0xd3, 0x17}}
	ksDataFormatSubtypeFloat = guid{0x00000003, 0x0000, 0x0010, [8]byte{0x80, 0x00, 0x00, 0xaa, 0x00, 0x38, 0x9b, 0x71}}
	pkeyDeviceFriendlyName   = propertyKey{
		fmtid: guid{0xa45c254e, 0xdf1c, 0x4efd, [8]byte{0x80, 0x20, 0x67, 0xd1, 0x46, 0xa8, 0x50, 0xe0}},
		pid:   14,
	}

	ole32                      = syscall.NewLazyDLL("ole32.dll")
	kernel32                   = syscall.NewLazyDLL("kernel32.dll")
	procCoInitializeEx         = ole32.NewProc("CoInitializeEx")
	procCoUninitialize         = ole32.NewProc("CoUninitialize")
	procCoCreateInstance       = ole32.NewProc("CoCreateInstance")
	procCoTaskMemFree          = ole32.NewProc("CoTaskMemFree")
	procPropVariantClear       = ole32.NewProc("PropVariantClear")
	procCreateEventW           = kernel32.NewProc("CreateEventW")
	procSetEvent               = kernel32.NewProc("SetEvent")
	procCloseHandle            = kernel32.NewProc("CloseHandle")
	procWaitForMultipleObjects = kernel32.NewProc("WaitForMultipleObjects")
)

const (
	clsctxAll                     = 0x17
	coinitMultithreaded           = 0
	eRender                       = 0
	eCapture                      = 1
	eConsole                      = 0
	deviceStateActive             = 0x00000001
	stgmRead                      = 0
	vtLPWSTR                      = 31
	waveFormatIEEEFloatTag        = 3
	waveFormatExtensibleTag       = 0xfffe
	speakerFrontCenter            = 0x4
	speakerFrontLeft              = 0x1
	speakerFrontRight             = 0x2
	audclntShareModeShared        = 0
	audclntStreamFlagsLoopback    = 0x00020000
	audclntStreamFlagsEventCB     = 0x00040000
	audclntStreamFlagsAutoConvert = 0x80000000
	audclntStreamFlagsSRCQuality  = 0x08000000
	audclntBufferFlagsSilent      = 0x2
	waitObject0                   = 0
	waitTimeout                   = 0x00000102
	hrNotFound                    = 0x80070490
	hrAccessDenied                = 0x80070005

	winLoopbackPrefix = "loopback:"
)

//go:uintptrescapes
func comCall(obj uintptr, i int, args ...uintptr) uintptr {
	var a [16]uintptr
	a[0] = obj
	n := copy(a[1:], args)
	r, _, _ := syscall.SyscallN(comMethod(obj, i), a[:n+1]...)
	return r
}

func comMethod(obj uintptr, i int) uintptr {
	vtbl := *(*uintptr)(nativePtr(obj))
	return *(*uintptr)(unsafe.Add(nativePtr(vtbl), i*int(unsafe.Sizeof(uintptr(0)))))
}

func nativePtr(addr uintptr) unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(&addr)) }

func hrFailed(hr uintptr) bool { return int32(uint32(hr)) < 0 }

func hrError(what string, hr uintptr) error {
	switch uint32(hr) {
	case hrNotFound:
		return fmt.Errorf("%w (%s)", ErrNoDevice, what)
	case hrAccessDenied:
		return fmt.Errorf("%w (%s)", ErrPermissionDenied, what)
	default:
		return fmt.Errorf("audiocapture: %s failed (HRESULT %#08x)", what, uint32(hr))
	}
}

func comRelease(obj uintptr) {
	if obj != 0 {
		comCall(obj, 2)
	}
}

func utf16PtrToString(p *uint16) string {
	if p == nil {
		return ""
	}
	n := 0
	for *(*uint16)(unsafe.Add(unsafe.Pointer(p), n*2)) != 0 {
		n++
	}
	return syscall.UTF16ToString(unsafe.Slice(p, n))
}

func wasapiDeviceInfo(dev uintptr) (id, name string, ch, rate int) {
	var p *uint16
	if hr := comCall(dev, 5, uintptr(unsafe.Pointer(&p))); !hrFailed(hr) && p != nil {
		id = utf16PtrToString(p)
		procCoTaskMemFree.Call(uintptr(unsafe.Pointer(p)))
	}
	var store uintptr
	if hr := comCall(dev, 4, stgmRead, uintptr(unsafe.Pointer(&store))); !hrFailed(hr) && store != 0 {
		var pv propVariant
		if hr2 := comCall(store, 5, uintptr(unsafe.Pointer(&pkeyDeviceFriendlyName)), uintptr(unsafe.Pointer(&pv))); !hrFailed(hr2) {
			if pv.vt == vtLPWSTR && pv.val != 0 {
				name = utf16PtrToString((*uint16)(nativePtr(pv.val)))
			}
			procPropVariantClear.Call(uintptr(unsafe.Pointer(&pv)))
		}
		comRelease(store)
	}
	var client uintptr
	if hr := comCall(dev, 3, uintptr(unsafe.Pointer(&iidIAudioClient)), clsctxAll, 0, uintptr(unsafe.Pointer(&client))); !hrFailed(hr) && client != 0 {
		var wf *waveFormatEx
		if hr2 := comCall(client, 8, uintptr(unsafe.Pointer(&wf))); !hrFailed(hr2) && wf != nil {
			ch = int(wf.channels)
			rate = int(wf.samplesPerSec)
			procCoTaskMemFree.Call(uintptr(unsafe.Pointer(wf)))
		}
		comRelease(client)
	}
	if name == "" {
		name = id
	}
	return id, name, ch, rate
}

func wasapiDefaultEndpointID(enumerator uintptr, dataFlow uintptr) string {
	var dev uintptr
	if hr := comCall(enumerator, 4, dataFlow, eConsole, uintptr(unsafe.Pointer(&dev))); hrFailed(hr) || dev == 0 {
		return ""
	}
	defer comRelease(dev)
	var p *uint16
	if hr := comCall(dev, 5, uintptr(unsafe.Pointer(&p))); hrFailed(hr) || p == nil {
		return ""
	}
	defer procCoTaskMemFree.Call(uintptr(unsafe.Pointer(p)))
	return utf16PtrToString(p)
}

func (windowsBackend) Devices() ([]Device, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	hrInit, _, _ := procCoInitializeEx.Call(0, coinitMultithreaded)
	if !hrFailed(hrInit) {
		defer procCoUninitialize.Call()
	}

	var enumerator uintptr
	if hr, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)), 0, clsctxAll,
		uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)), uintptr(unsafe.Pointer(&enumerator)),
	); hrFailed(hr) {
		return nil, hrError("CoCreateInstance(MMDeviceEnumerator)", hr)
	}
	defer comRelease(enumerator)

	var devs []Device
	enumFlow := func(flow uintptr, kind DeviceKind, prefix, suffix string) {
		defID := wasapiDefaultEndpointID(enumerator, flow)
		var coll uintptr
		if hr := comCall(enumerator, 3, flow, deviceStateActive, uintptr(unsafe.Pointer(&coll))); hrFailed(hr) || coll == 0 {
			return
		}
		defer comRelease(coll)
		var count uint32
		if hr := comCall(coll, 3, uintptr(unsafe.Pointer(&count))); hrFailed(hr) {
			return
		}
		for i := range count {
			var dev uintptr
			if hr := comCall(coll, 4, uintptr(i), uintptr(unsafe.Pointer(&dev))); hrFailed(hr) || dev == 0 {
				continue
			}
			id, name, ch, rate := wasapiDeviceInfo(dev)
			comRelease(dev)
			if id == "" {
				continue
			}
			devs = append(devs, Device{
				ID:         prefix + id,
				Name:       name + suffix,
				Kind:       kind,
				Channels:   ch,
				SampleRate: rate,
				IsDefault:  id == defID,
			})
		}
	}

	enumFlow(eCapture, KindMicrophone, "", "")
	enumFlow(eRender, KindSystem, winLoopbackPrefix, " (System Audio)")
	return devs, nil
}

type wasapiCaptureStream struct {
	format    Format
	loopback  bool
	client    uintptr
	capture   uintptr
	audioEv   uintptr
	stopEv    uintptr
	left      []float32
	leftBuf   []float32

	mu       sync.Mutex
	closed   bool
	readers  int
	disposed bool
	comReady atomic.Bool
}

func (windowsBackend) Open(req StreamRequest) (Stream, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	hrInit, _, _ := procCoInitializeEx.Call(0, coinitMultithreaded)
	if !hrFailed(hrInit) {
		defer procCoUninitialize.Call()
	}

	var enumerator uintptr
	if hr, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)), 0, clsctxAll,
		uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)), uintptr(unsafe.Pointer(&enumerator)),
	); hrFailed(hr) {
		return nil, hrError("CoCreateInstance(MMDeviceEnumerator)", hr)
	}
	defer comRelease(enumerator)

	loopback := req.SystemAudio || strings.HasPrefix(req.DeviceID, winLoopbackPrefix)
	rawID := strings.TrimPrefix(req.DeviceID, winLoopbackPrefix)

	var dev uintptr
	if rawID != "" && rawID != "system" {
		u16, err := syscall.UTF16PtrFromString(rawID)
		if err != nil {
			return nil, err
		}
		if hr := comCall(enumerator, 5, uintptr(unsafe.Pointer(u16)), uintptr(unsafe.Pointer(&dev))); hrFailed(hr) {
			if uint32(hr) == hrNotFound {
				return nil, fmt.Errorf("%w: %q", ErrDeviceNotFound, req.DeviceID)
			}
			return nil, hrError("IMMDeviceEnumerator.GetDevice", hr)
		}
	} else {
		flow := uintptr(eCapture)
		if loopback {
			flow = eRender
		}
		if hr := comCall(enumerator, 4, flow, eConsole, uintptr(unsafe.Pointer(&dev))); hrFailed(hr) {
			return nil, hrError("IMMDeviceEnumerator.GetDefaultAudioEndpoint", hr)
		}
	}
	defer comRelease(dev)

	var client uintptr
	if hr := comCall(dev, 3, uintptr(unsafe.Pointer(&iidIAudioClient)), clsctxAll, 0, uintptr(unsafe.Pointer(&client))); hrFailed(hr) {
		return nil, hrError("IMMDevice.Activate(IAudioClient)", hr)
	}

	actualFmt := req.Format
	var flags uintptr
	var wfPtr uintptr
	var mixFmt *waveFormatEx
	var wf waveFormatExtensible

	if loopback {
		// WASAPI loopback requires the endpoint's exact mix format (which is
		// IEEE float32 on Windows Vista+ shared mode). Recorder resamples
		// transparently to req.Format if needed.
		if hr := comCall(client, 8, uintptr(unsafe.Pointer(&mixFmt))); hrFailed(hr) || mixFmt == nil {
			comRelease(client)
			return nil, hrError("IAudioClient.GetMixFormat", hr)
		}
		defer procCoTaskMemFree.Call(uintptr(unsafe.Pointer(mixFmt)))
		actualFmt = Format{
			SampleRate: int(mixFmt.samplesPerSec),
			Channels:   int(mixFmt.channels),
		}
		wfPtr = uintptr(unsafe.Pointer(mixFmt))
		flags = audclntStreamFlagsLoopback
	} else {
		mask := uint32(speakerFrontCenter)
		if actualFmt.Channels == 2 {
			mask = speakerFrontLeft | speakerFrontRight
		}
		wf = waveFormatExtensible{
			formatTag:      waveFormatExtensibleTag,
			channels:       uint16(actualFmt.Channels),
			samplesPerSec:  uint32(actualFmt.SampleRate),
			avgBytesPerSec: uint32(actualFmt.SampleRate * actualFmt.Channels * 4),
			blockAlign:     uint16(actualFmt.Channels * 4),
			bitsPerSample:  32,
			size:           22,
			validBits:      32,
			channelMask:    mask,
			subFormat:      ksDataFormatSubtypeFloat,
		}
		wfPtr = uintptr(unsafe.Pointer(&wf))
		flags = audclntStreamFlagsEventCB | audclntStreamFlagsAutoConvert | audclntStreamFlagsSRCQuality
	}

	bufDur := max(req.FrameDuration*4, 80*time.Millisecond)
	duration100ns := uintptr(bufDur / 100)
	if hr := comCall(client, 3, audclntShareModeShared, flags, duration100ns, 0, wfPtr, 0); hrFailed(hr) {
		comRelease(client)
		return nil, hrError("IAudioClient.Initialize", hr)
	}

	var capture uintptr
	if hr := comCall(client, 14, uintptr(unsafe.Pointer(&iidIAudioCaptureClient)), uintptr(unsafe.Pointer(&capture))); hrFailed(hr) {
		comRelease(client)
		return nil, hrError("IAudioClient.GetService(IAudioCaptureClient)", hr)
	}

	stopEv, _, err := procCreateEventW.Call(0, 1, 0, 0) // manual-reset event
	if stopEv == 0 {
		comRelease(capture)
		comRelease(client)
		return nil, fmt.Errorf("audiocapture: CreateEvent failed: %w", err)
	}

	var audioEv uintptr
	if !loopback {
		audioEv, _, err = procCreateEventW.Call(0, 0, 0, 0)
		if audioEv == 0 {
			procCloseHandle.Call(stopEv)
			comRelease(capture)
			comRelease(client)
			return nil, fmt.Errorf("audiocapture: CreateEvent failed: %w", err)
		}
		if hr := comCall(client, 13, audioEv); hrFailed(hr) {
			procCloseHandle.Call(audioEv)
			procCloseHandle.Call(stopEv)
			comRelease(capture)
			comRelease(client)
			return nil, hrError("IAudioClient.SetEventHandle", hr)
		}
	}

	if hr := comCall(client, 10); hrFailed(hr) {
		if audioEv != 0 {
			procCloseHandle.Call(audioEv)
		}
		procCloseHandle.Call(stopEv)
		comRelease(capture)
		comRelease(client)
		return nil, hrError("IAudioClient.Start", hr)
	}

	return &wasapiCaptureStream{
		format:   actualFmt,
		loopback: loopback,
		client:   client,
		capture:  capture,
		audioEv:  audioEv,
		stopEv:   stopEv,
	}, nil
}

func (s *wasapiCaptureStream) Format() Format { return s.format }

func (s *wasapiCaptureStream) Read(dst []float32) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	if len(s.left) > 0 {
		n := copy(dst, s.left)
		s.left = s.left[n:]
		return n, nil
	}

	if !s.comReady.Swap(true) {
		// Ensure this capture goroutine's OS thread belongs to the COM MTA.
		runtime.LockOSThread()
		procCoInitializeEx.Call(0, coinitMultithreaded)
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return 0, io.EOF
	}
	s.readers++
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.readers--
		shouldDispose := s.closed && s.readers == 0 && !s.disposed
		if shouldDispose {
			s.disposed = true
		}
		s.mu.Unlock()
		if shouldDispose {
			s.disposeNow()
		}
	}()

	ch := s.format.Channels
	for {
		var packetFrames uint32
		if hr, _, _ := syscall.SyscallN(comMethod(s.capture, 5), s.capture, uintptr(unsafe.Pointer(&packetFrames))); hrFailed(hr) {
			return 0, hrError("IAudioCaptureClient.GetNextPacketSize", hr)
		}
		if packetFrames > 0 {
			var data unsafe.Pointer
			var numFrames uint32
			var flags uint32
			if hr, _, _ := syscall.SyscallN(
				comMethod(s.capture, 3), s.capture,
				uintptr(unsafe.Pointer(&data)),
				uintptr(unsafe.Pointer(&numFrames)),
				uintptr(unsafe.Pointer(&flags)),
				0, 0,
			); hrFailed(hr) {
				return 0, hrError("IAudioCaptureClient.GetBuffer", hr)
			}
			totalSamples := int(numFrames) * ch
			var copied int
			if totalSamples > 0 {
				if flags&audclntBufferFlagsSilent != 0 || data == nil {
					copied = min(len(dst), totalSamples)
					clear(dst[:copied])
					if copied < totalSamples {
						rem := totalSamples - copied
						if cap(s.leftBuf) < rem {
							s.leftBuf = make([]float32, rem)
						}
						s.left = s.leftBuf[:rem]
						clear(s.left)
					}
				} else {
					src := unsafe.Slice((*float32)(data), totalSamples)
					copied = copy(dst, src)
					if copied < totalSamples {
						rem := totalSamples - copied
						if cap(s.leftBuf) < rem {
							s.leftBuf = make([]float32, rem)
						}
						s.left = s.leftBuf[:rem]
						copy(s.left, src[copied:])
					}
				}
			}
			if hr, _, _ := syscall.SyscallN(comMethod(s.capture, 4), s.capture, uintptr(numFrames)); hrFailed(hr) {
				return copied, hrError("IAudioCaptureClient.ReleaseBuffer", hr)
			}
			if copied > 0 {
				return copied, nil
			}
			continue
		}

		// No packet ready yet: wait for audio event or stop event.
		if s.loopback {
			handles := [1]uintptr{s.stopEv}
			r, _, _ := procWaitForMultipleObjects.Call(1, uintptr(unsafe.Pointer(&handles[0])), 0, 10)
			if r == waitObject0 {
				return 0, io.EOF
			}
		} else {
			handles := [2]uintptr{s.stopEv, s.audioEv}
			r, _, _ := procWaitForMultipleObjects.Call(2, uintptr(unsafe.Pointer(&handles[0])), 0, 100)
			if r == waitObject0 {
				return 0, io.EOF
			}
		}

		s.mu.Lock()
		closed := s.closed
		s.mu.Unlock()
		if closed {
			return 0, io.EOF
		}
	}
}

func (s *wasapiCaptureStream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	stopEv := s.stopEv
	shouldDispose := s.readers == 0 && !s.disposed
	if shouldDispose {
		s.disposed = true
	}
	s.mu.Unlock()

	if stopEv != 0 {
		procSetEvent.Call(stopEv)
	}
	if shouldDispose {
		s.disposeNow()
	}
	return nil
}

func (s *wasapiCaptureStream) disposeNow() {
	if s.client != 0 {
		comCall(s.client, 11) // Stop
	}
	comRelease(s.capture)
	comRelease(s.client)
	s.capture, s.client = 0, 0
	if s.audioEv != 0 {
		procCloseHandle.Call(s.audioEv)
		s.audioEv = 0
	}
	if s.stopEv != 0 {
		procCloseHandle.Call(s.stopEv)
		s.stopEv = 0
	}
}
