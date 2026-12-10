//go:build darwin && !ios

package audiocapture

import (
	"errors"
	"fmt"
	"io"
	"math"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// macOS captures microphones via AudioToolbox AudioQueueNewInput (with
// dispatch_semaphore_signal as the callback so ZERO Go code runs on CoreAudio's
// real-time thread), enumerates devices via CoreAudio HAL, and captures system
// audio loopback on macOS 14.2+ via CoreAudio Process Tap + private aggregate
// device.

type darwinBackend struct{}

func defaultBackend() Backend { return darwinBackend{} }

// CoreAudio / AudioToolbox structs.

type audioStreamBasicDescription struct {
	sampleRate       float64
	formatID         uint32
	formatFlags      uint32
	bytesPerPacket   uint32
	framesPerPacket  uint32
	bytesPerFrame    uint32
	channelsPerFrame uint32
	bitsPerChannel   uint32
	reserved         uint32
}

type audioQueueBuffer struct {
	audioDataBytesCapacity uint32
	audioData              unsafe.Pointer
	audioDataByteSize      uint32
	userData               uintptr
	packetDescCapacity     uint32
	packetDescs            uintptr
	packetDescCount        uint32
}

type audioObjectPropertyAddress struct {
	selector uint32
	scope    uint32
	element  uint32
}

type audioBuffer struct {
	numberChannels uint32
	dataByteSize   uint32
	data           uintptr
}

const (
	// AudioFormat & AudioQueue constants.
	kAudioFormatLinearPCM          = 0x6C70636D // 'lpcm'
	kAudioFormatFlagIsFloat        = 1
	kAudioFormatFlagIsPacked       = 8
	kAudioQueuePropertyCurDevice   = 0x61716364 // 'aqcd'
	kAudioObjectSystemObject       = 1
	kAudioObjectPropertyScopeGlob  = 0x676C6F62 // 'glob'
	kAudioObjectPropertyScopeInput = 0x696E7074 // 'inpt'
	kAudioObjectPropertyElemMain   = 0

	// CoreAudio property selectors.
	kAudioHardwarePropertyDevices                   = 0x64657623 // 'dev#'
	kAudioHardwarePropertyDefaultInputDevice        = 0x64496E20 // 'dIn '
	kAudioHardwarePropertyTranslatePIDToProcObj     = 0x69643270 // 'id2p'
	kAudioDevicePropertyDeviceUID                   = 0x75696420 // 'uid '
	kAudioObjectPropertyName                        = 0x6C6E616D // 'lnam'
	kAudioDevicePropertyStreamConfiguration         = 0x736C6179 // 'slay'
	kAudioDevicePropertyNominalSampleRate           = 0x6E737274 // 'nsrt'
	kAudioTapPropertyUID                            = 0x74756964 // 'tuid'
	kCFStringEncodingUTF8                    uint32 = 0x08000100
	dispatchTimeNow                                 = 0

	darwinSystemDeviceID = "system"
)

var (
	darwinOnce sync.Once
	darwinErr  error

	// AudioToolbox.
	audioQueueNewInput       func(format *audioStreamBasicDescription, callback uintptr, user uintptr, runLoop, runLoopMode uintptr, flags uint32, out *uintptr) int32
	audioQueueAllocateBuffer func(q uintptr, size uint32, out **audioQueueBuffer) int32
	audioQueueSetProperty    func(q uintptr, prop uint32, data unsafe.Pointer, size uint32) int32
	audioQueueStart          func(q uintptr, at uintptr) int32
	audioQueueStop           func(q uintptr, immediate bool) int32
	audioQueueDispose        func(q uintptr, immediate bool) int32
	audioQueueEnqueueBuffer  uintptr // hot path via cCaller

	// CoreAudio HAL.
	audioObjectGetPropertyDataSize    func(obj uint32, addr *audioObjectPropertyAddress, qualSize uint32, qual unsafe.Pointer, outSize *uint32) int32
	audioObjectGetPropertyData        func(obj uint32, addr *audioObjectPropertyAddress, qualSize uint32, qual unsafe.Pointer, ioSize *uint32, out unsafe.Pointer) int32
	audioHardwareCreateAggregateDev   func(desc uintptr, outDeviceID *uint32) int32
	audioHardwareDestroyAggregateDev  func(deviceID uint32) int32
	audioHardwareCreateProcessTap     func(desc uintptr, outTapID *uint32) int32
	audioHardwareDestroyProcessTap    func(tapID uint32) int32
	darwinHasProcessTap               bool

	// CoreFoundation.
	cfRelease                     func(ref uintptr)
	cfStringCreateWithCString     func(alloc uintptr, cstr *byte, enc uint32) uintptr
	cfStringGetLength             func(s uintptr) int64
	cfStringGetMaxSizeForEncoding func(length int64, enc uint32) int64
	cfStringGetCString            func(s uintptr, buf *byte, bufSize int64, enc uint32) bool

	// libdispatch & libobjc.
	dispatchSemaphoreCreate func(value int) uintptr
	dispatchRelease         func(obj uintptr)
	dispatchSemaphoreWait   uintptr // hot path via cCaller
	dispatchSemaphoreSignal uintptr // AudioQueue callback + Close wakeup
	dispatchTime            uintptr // hot path via cCaller
	objcPoolPush            uintptr
	objcPoolPop             uintptr
)

func loadDarwinAudio() error {
	darwinOnce.Do(func() {
		atLib, err := purego.Dlopen("/System/Library/Frameworks/AudioToolbox.framework/AudioToolbox", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			darwinErr = fmt.Errorf("audiocapture: load AudioToolbox: %w", err)
			return
		}
		caLib, err := purego.Dlopen("/System/Library/Frameworks/CoreAudio.framework/CoreAudio", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			darwinErr = fmt.Errorf("audiocapture: load CoreAudio: %w", err)
			return
		}
		cfLib, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			darwinErr = fmt.Errorf("audiocapture: load CoreFoundation: %w", err)
			return
		}
		// Ensure Foundation is loaded for NSString/NSArray/NSDictionary when using Process Tap.
		_, _ = purego.Dlopen("/System/Library/Frameworks/Foundation.framework/Foundation", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		objcLib, err := purego.Dlopen("/usr/lib/libobjc.A.dylib", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			darwinErr = fmt.Errorf("audiocapture: load libobjc: %w", err)
			return
		}

		purego.RegisterLibFunc(&audioQueueNewInput, atLib, "AudioQueueNewInput")
		purego.RegisterLibFunc(&audioQueueAllocateBuffer, atLib, "AudioQueueAllocateBuffer")
		purego.RegisterLibFunc(&audioQueueSetProperty, atLib, "AudioQueueSetProperty")
		purego.RegisterLibFunc(&audioQueueStart, atLib, "AudioQueueStart")
		purego.RegisterLibFunc(&audioQueueStop, atLib, "AudioQueueStop")
		purego.RegisterLibFunc(&audioQueueDispose, atLib, "AudioQueueDispose")
		audioQueueEnqueueBuffer = cFunc(atLib, "AudioQueueEnqueueBuffer")

		purego.RegisterLibFunc(&audioObjectGetPropertyDataSize, caLib, "AudioObjectGetPropertyDataSize")
		purego.RegisterLibFunc(&audioObjectGetPropertyData, caLib, "AudioObjectGetPropertyData")
		purego.RegisterLibFunc(&audioHardwareCreateAggregateDev, caLib, "AudioHardwareCreateAggregateDevice")
		purego.RegisterLibFunc(&audioHardwareDestroyAggregateDev, caLib, "AudioHardwareDestroyAggregateDevice")

		if sym, err := purego.Dlsym(caLib, "AudioHardwareCreateProcessTap"); err == nil && sym != 0 {
			if symD, err := purego.Dlsym(caLib, "AudioHardwareDestroyProcessTap"); err == nil && symD != 0 {
				purego.RegisterFunc(&audioHardwareCreateProcessTap, sym)
				purego.RegisterFunc(&audioHardwareDestroyProcessTap, symD)
				if objc.GetClass("CATapDescription") != 0 {
					darwinHasProcessTap = true
				}
			}
		}

		purego.RegisterLibFunc(&cfRelease, cfLib, "CFRelease")
		purego.RegisterLibFunc(&cfStringCreateWithCString, cfLib, "CFStringCreateWithCString")
		purego.RegisterLibFunc(&cfStringGetLength, cfLib, "CFStringGetLength")
		purego.RegisterLibFunc(&cfStringGetMaxSizeForEncoding, cfLib, "CFStringGetMaximumSizeForEncoding")
		purego.RegisterLibFunc(&cfStringGetCString, cfLib, "CFStringGetCString")

		purego.RegisterLibFunc(&dispatchSemaphoreCreate, purego.RTLD_DEFAULT, "dispatch_semaphore_create")
		purego.RegisterLibFunc(&dispatchRelease, purego.RTLD_DEFAULT, "dispatch_release")
		dispatchSemaphoreWait = cFunc(purego.RTLD_DEFAULT, "dispatch_semaphore_wait")
		dispatchSemaphoreSignal = cFunc(purego.RTLD_DEFAULT, "dispatch_semaphore_signal")
		dispatchTime = cFunc(purego.RTLD_DEFAULT, "dispatch_time")
		objcPoolPush = cFunc(objcLib, "objc_autoreleasePoolPush")
		objcPoolPop = cFunc(objcLib, "objc_autoreleasePoolPop")
	})
	return darwinErr
}

func cfStringToGo(ref uintptr) string {
	if ref == 0 {
		return ""
	}
	n := cfStringGetLength(ref)
	if n <= 0 {
		return ""
	}
	maxLen := cfStringGetMaxSizeForEncoding(n, kCFStringEncodingUTF8) + 1
	buf := make([]byte, maxLen)
	if !cfStringGetCString(ref, &buf[0], maxLen, kCFStringEncodingUTF8) {
		return ""
	}
	for i, b := range buf {
		if b == 0 {
			return string(buf[:i])
		}
	}
	return string(buf)
}

func goStringToCF(s string) uintptr {
	b := append([]byte(s), 0)
	ref := cfStringCreateWithCString(0, &b[0], kCFStringEncodingUTF8)
	runtime.KeepAlive(b)
	return ref
}

func darwinDefaultInputDeviceID() uint32 {
	addr := audioObjectPropertyAddress{
		selector: kAudioHardwarePropertyDefaultInputDevice,
		scope:    kAudioObjectPropertyScopeGlob,
		element:  kAudioObjectPropertyElemMain,
	}
	var devID uint32
	size := uint32(unsafe.Sizeof(devID))
	if st := audioObjectGetPropertyData(kAudioObjectSystemObject, &addr, 0, nil, &size, unsafe.Pointer(&devID)); st != 0 {
		return 0
	}
	return devID
}

func darwinDeviceInputChannels(devID uint32) int {
	addr := audioObjectPropertyAddress{
		selector: kAudioDevicePropertyStreamConfiguration,
		scope:    kAudioObjectPropertyScopeInput,
		element:  kAudioObjectPropertyElemMain,
	}
	var size uint32
	if st := audioObjectGetPropertyDataSize(devID, &addr, 0, nil, &size); st != 0 || size < 8 {
		return 0
	}
	raw := make([]byte, size)
	if st := audioObjectGetPropertyData(devID, &addr, 0, nil, &size, unsafe.Pointer(&raw[0])); st != 0 {
		return 0
	}
	numBufs := *(*uint32)(unsafe.Pointer(&raw[0]))
	// On 64-bit Darwin, AudioBufferList has 4 bytes padding after mNumberBuffers
	// because AudioBuffer contains a void* (8-byte aligned).
	const bufOffset = 8
	bufSize := int(unsafe.Sizeof(audioBuffer{}))
	total := 0
	for i := range int(numBufs) {
		off := bufOffset + i*bufSize
		if off+bufSize > len(raw) {
			break
		}
		ab := (*audioBuffer)(unsafe.Pointer(&raw[off]))
		total += int(ab.numberChannels)
	}
	runtime.KeepAlive(raw)
	return total
}

func darwinDeviceStringProp(devID uint32, selector uint32) string {
	addr := audioObjectPropertyAddress{
		selector: selector,
		scope:    kAudioObjectPropertyScopeGlob,
		element:  kAudioObjectPropertyElemMain,
	}
	var ref uintptr
	size := uint32(unsafe.Sizeof(ref))
	if st := audioObjectGetPropertyData(devID, &addr, 0, nil, &size, unsafe.Pointer(&ref)); st != 0 || ref == 0 {
		return ""
	}
	defer cfRelease(ref)
	return cfStringToGo(ref)
}

func darwinDeviceSampleRate(devID uint32) int {
	addr := audioObjectPropertyAddress{
		selector: kAudioDevicePropertyNominalSampleRate,
		scope:    kAudioObjectPropertyScopeGlob,
		element:  kAudioObjectPropertyElemMain,
	}
	var rate float64
	size := uint32(unsafe.Sizeof(rate))
	if st := audioObjectGetPropertyData(devID, &addr, 0, nil, &size, unsafe.Pointer(&rate)); st != 0 {
		return 0
	}
	return int(math.Round(rate))
}

func (darwinBackend) Devices() ([]Device, error) {
	if err := loadDarwinAudio(); err != nil {
		return nil, err
	}
	addr := audioObjectPropertyAddress{
		selector: kAudioHardwarePropertyDevices,
		scope:    kAudioObjectPropertyScopeGlob,
		element:  kAudioObjectPropertyElemMain,
	}
	var size uint32
	if st := audioObjectGetPropertyDataSize(kAudioObjectSystemObject, &addr, 0, nil, &size); st != 0 {
		return nil, fmt.Errorf("audiocapture: CoreAudio device list size failed (OSStatus %d)", st)
	}
	count := int(size) / 4
	ids := make([]uint32, count)
	if count > 0 {
		if st := audioObjectGetPropertyData(kAudioObjectSystemObject, &addr, 0, nil, &size, unsafe.Pointer(&ids[0])); st != 0 {
			return nil, fmt.Errorf("audiocapture: CoreAudio device list failed (OSStatus %d)", st)
		}
	}
	defID := darwinDefaultInputDeviceID()
	devs := make([]Device, 0, count+1)
	for _, id := range ids {
		ch := darwinDeviceInputChannels(id)
		if ch <= 0 {
			continue
		}
		uid := darwinDeviceStringProp(id, kAudioDevicePropertyDeviceUID)
		if uid == "" {
			continue
		}
		name := darwinDeviceStringProp(id, kAudioObjectPropertyName)
		if name == "" {
			name = uid
		}
		devs = append(devs, Device{
			ID:         uid,
			Name:       name,
			Kind:       KindMicrophone,
			Channels:   ch,
			SampleRate: darwinDeviceSampleRate(id),
			IsDefault:  id == defID,
		})
	}
	if darwinHasProcessTap {
		devs = append(devs, Device{
			ID:         darwinSystemDeviceID,
			Name:       "System Audio",
			Kind:       KindSystem,
			Channels:   2,
			SampleRate: 48000,
			IsDefault:  true,
		})
	}
	return devs, nil
}

// aqCaptureStream captures via AudioQueueNewInput using dispatch_semaphore_signal
// as the callback so no Go code runs on CoreAudio's real-time thread.
type aqCaptureStream struct {
	format  Format
	q       uintptr
	sema    uintptr
	bufs    []*audioQueueBuffer
	next    int
	left    []float32 // residual samples if caller's dst was smaller than one AQ buffer
	leftBuf []float32
	c       cCaller

	// Optional CoreAudio Process Tap + aggregate device for SystemAudio capture.
	tapID       uint32
	aggDeviceID uint32

	// Refcount coordinates safe disposal when Close() races with Read().
	mu      sync.Mutex
	closed  bool
	readers int
	disposed bool
}

func (darwinBackend) Open(req StreamRequest) (Stream, error) {
	if err := loadDarwinAudio(); err != nil {
		return nil, err
	}
	f := req.Format
	var (
		targetUID   string
		tapID       uint32
		aggDeviceID uint32
	)
	if req.SystemAudio || req.DeviceID == darwinSystemDeviceID {
		uid, tID, aID, err := createDarwinSystemTap(f.Channels, req.ExcludePIDs)
		if err != nil {
			return nil, err
		}
		targetUID = uid
		tapID = tID
		aggDeviceID = aID
	} else if req.DeviceID != "" {
		// Verify device exists so callers get ErrDeviceNotFound for bad IDs.
		devs, err := (darwinBackend{}).Devices()
		if err != nil {
			return nil, err
		}
		found := false
		for _, d := range devs {
			if d.ID == req.DeviceID && d.Kind == KindMicrophone {
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("%w: %q", ErrDeviceNotFound, req.DeviceID)
		}
		targetUID = req.DeviceID
	}

	cleanupTap := func() {
		if aggDeviceID != 0 {
			audioHardwareDestroyAggregateDev(aggDeviceID)
		}
		if tapID != 0 {
			audioHardwareDestroyProcessTap(tapID)
		}
	}

	framesPerBuf := max(128, f.FramesForDuration(req.FrameDuration))
	// Queue at least 6 buffers (~120 ms at 20 ms/buf) to absorb OS scheduling jitter.
	const numBufs = 6
	desc := audioStreamBasicDescription{
		sampleRate:       float64(f.SampleRate),
		formatID:         kAudioFormatLinearPCM,
		formatFlags:      kAudioFormatFlagIsFloat | kAudioFormatFlagIsPacked,
		bytesPerPacket:   uint32(f.Channels * 4),
		framesPerPacket:  1,
		bytesPerFrame:    uint32(f.Channels * 4),
		channelsPerFrame: uint32(f.Channels),
		bitsPerChannel:   32,
	}

	sema := dispatchSemaphoreCreate(0)
	if sema == 0 {
		cleanupTap()
		return nil, errors.New("audiocapture: dispatch_semaphore_create failed")
	}

	d := &aqCaptureStream{
		format:      f,
		sema:        sema,
		bufs:        make([]*audioQueueBuffer, numBufs),
		tapID:       tapID,
		aggDeviceID: aggDeviceID,
	}

	if st := audioQueueNewInput(&desc, dispatchSemaphoreSignal, d.sema, 0, 0, 0, &d.q); st != 0 {
		dispatchRelease(d.sema)
		cleanupTap()
		return nil, darwinOSStatusError("AudioQueueNewInput", st)
	}

	if targetUID != "" {
		cfUID := goStringToCF(targetUID)
		st := audioQueueSetProperty(d.q, kAudioQueuePropertyCurDevice, unsafe.Pointer(&cfUID), uint32(unsafe.Sizeof(cfUID)))
		cfRelease(cfUID)
		if st != 0 {
			d.disposeNow()
			return nil, darwinOSStatusError("AudioQueueSetProperty(CurrentDevice)", st)
		}
	}

	bufBytes := uint32(framesPerBuf * f.Channels * 4)
	for i := range d.bufs {
		if st := audioQueueAllocateBuffer(d.q, bufBytes, &d.bufs[i]); st != 0 {
			d.disposeNow()
			return nil, darwinOSStatusError("AudioQueueAllocateBuffer", st)
		}
		if st := int32(d.c.call(audioQueueEnqueueBuffer, d.q, uintptr(unsafe.Pointer(d.bufs[i])), 0, 0)); st != 0 {
			d.disposeNow()
			return nil, darwinOSStatusError("AudioQueueEnqueueBuffer", st)
		}
	}

	if st := audioQueueStart(d.q, 0); st != 0 {
		d.disposeNow()
		return nil, darwinOSStatusError("AudioQueueStart", st)
	}

	return d, nil
}

func darwinOSStatusError(what string, st int32) error {
	// Common CoreAudio / AudioToolbox error codes.
	switch st {
	case -50: // paramErr
		return fmt.Errorf("audiocapture: %s invalid parameter (OSStatus %d)", what, st)
	case 0x21707269, -66632: // '!pri' or kAudioQueueErr_Permissions
		return fmt.Errorf("%w (%s OSStatus %d)", ErrPermissionDenied, what, st)
	case -66681: // kAudioQueueErr_InvalidDevice
		return fmt.Errorf("%w (%s OSStatus %d)", ErrNoDevice, what, st)
	default:
		return fmt.Errorf("audiocapture: %s failed (OSStatus %d)", what, st)
	}
}

func (d *aqCaptureStream) Format() Format { return d.format }

func (d *aqCaptureStream) Read(dst []float32) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	// Drain residual samples from a previous larger AQ buffer first.
	if len(d.left) > 0 {
		n := copy(dst, d.left)
		d.left = d.left[n:]
		return n, nil
	}

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return 0, io.EOF
	}
	d.readers++
	d.mu.Unlock()

	defer func() {
		d.mu.Lock()
		d.readers--
		shouldDispose := d.closed && d.readers == 0 && !d.disposed
		if shouldDispose {
			d.disposed = true
		}
		d.mu.Unlock()
		if shouldDispose {
			d.disposeNow()
		}
	}()

	// Wait for CoreAudio to fill the oldest queued buffer (zero allocations).
	for {
		deadline := d.c.call(dispatchTime, dispatchTimeNow, uintptr(250*time.Millisecond))
		waited := d.c.call(dispatchSemaphoreWait, d.sema, deadline)

		d.mu.Lock()
		closed := d.closed
		d.mu.Unlock()
		if closed {
			return 0, io.EOF
		}
		if waited == 0 {
			break
		}
	}

	b := d.bufs[d.next]
	d.next = (d.next + 1) % len(d.bufs)

	gotSamples := int(b.audioDataByteSize) / 4
	var copied int
	if gotSamples > 0 {
		src := unsafe.Slice((*float32)(b.audioData), gotSamples)
		copied = copy(dst, src)
		if copied < gotSamples {
			rem := gotSamples - copied
			if cap(d.leftBuf) < rem {
				d.leftBuf = make([]float32, rem)
			}
			d.left = d.leftBuf[:rem]
			copy(d.left, src[copied:])
		}
	}

	// Re-enqueue the buffer immediately for the next capture cycle.
	d.mu.Lock()
	closed := d.closed
	d.mu.Unlock()
	if !closed {
		if st := int32(d.c.call(audioQueueEnqueueBuffer, d.q, uintptr(unsafe.Pointer(b)), 0, 0)); st != 0 {
			return copied, darwinOSStatusError("AudioQueueEnqueueBuffer", st)
		}
	}
	return copied, nil
}

func (d *aqCaptureStream) Close() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	q := d.q
	sema := d.sema
	shouldDispose := d.readers == 0 && !d.disposed
	if shouldDispose {
		d.disposed = true
	}
	d.mu.Unlock()

	if q != 0 {
		audioQueueStop(q, true)
	}
	if sema != 0 {
		// Wake any blocked Read immediately.
		_, _, _ = purego.SyscallN(dispatchSemaphoreSignal, sema)
	}
	if shouldDispose {
		d.disposeNow()
	}
	return nil
}

func (d *aqCaptureStream) disposeNow() {
	if d.q != 0 {
		audioQueueStop(d.q, true)
		audioQueueDispose(d.q, true)
		d.q = 0
	}
	if d.aggDeviceID != 0 {
		audioHardwareDestroyAggregateDev(d.aggDeviceID)
		d.aggDeviceID = 0
	}
	if d.tapID != 0 {
		audioHardwareDestroyProcessTap(d.tapID)
		d.tapID = 0
	}
	if d.sema != 0 {
		dispatchRelease(d.sema)
		d.sema = 0
	}
}

// createDarwinSystemTap creates a CoreAudio Process Tap + private aggregate
// device on macOS 14.2+ for zero-dependency system audio loopback capture.
func createDarwinSystemTap(channels int, excludePIDs []int) (aggUID string, tapID, aggID uint32, err error) {
	if !darwinHasProcessTap {
		return "", 0, 0, fmt.Errorf("audiocapture: system audio capture requires macOS 14.2 or later: %w", errors.ErrUnsupported)
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool, _, _ := purego.SyscallN(objcPoolPush)
	defer purego.SyscallN(objcPoolPop, pool)

	// Translate excluded PIDs to CoreAudio AudioObjectIDs wrapped in NSNumber.
	nsMutableArray := objc.ID(objc.GetClass("NSMutableArray"))
	nsNumber := objc.ID(objc.GetClass("NSNumber"))
	nsString := objc.ID(objc.GetClass("NSString"))
	nsDict := objc.ID(objc.GetClass("NSMutableDictionary"))

	excludeArr := nsMutableArray.Send(objc.RegisterName("array"))
	selNumUint32 := objc.RegisterName("numberWithUnsignedInt:")
	selAddObj := objc.RegisterName("addObject:")

	for _, pid := range excludePIDs {
		p := int32(pid)
		var procObj uint32
		size := uint32(unsafe.Sizeof(procObj))
		addr := audioObjectPropertyAddress{
			selector: kAudioHardwarePropertyTranslatePIDToProcObj,
			scope:    kAudioObjectPropertyScopeGlob,
			element:  kAudioObjectPropertyElemMain,
		}
		if st := audioObjectGetPropertyData(kAudioObjectSystemObject, &addr, uint32(unsafe.Sizeof(p)), unsafe.Pointer(&p), &size, unsafe.Pointer(&procObj)); st == 0 && procObj != 0 {
			num := nsNumber.Send(selNumUint32, procObj)
			excludeArr.Send(selAddObj, num)
		}
	}

	tapDescCls := objc.ID(objc.GetClass("CATapDescription"))
	tapDesc := tapDescCls.Send(objc.RegisterName("alloc"))
	if channels == 1 {
		tapDesc = tapDesc.Send(objc.RegisterName("initMonoGlobalTapButExcludeProcesses:"), excludeArr)
	} else {
		tapDesc = tapDesc.Send(objc.RegisterName("initStereoGlobalTapButExcludeProcesses:"), excludeArr)
	}
	if tapDesc == 0 {
		return "", 0, 0, errors.New("audiocapture: failed to initialize CATapDescription")
	}
	defer tapDesc.Send(objc.RegisterName("release"))

	// Unmuted tap: audio still plays through the speakers while captured.
	tapDesc.Send(objc.RegisterName("setMuteBehavior:"), 0)

	if st := audioHardwareCreateProcessTap(uintptr(tapDesc), &tapID); st != 0 {
		return "", 0, 0, darwinOSStatusError("AudioHardwareCreateProcessTap", st)
	}

	tapUID := darwinDeviceStringProp(tapID, kAudioTapPropertyUID)
	if tapUID == "" {
		audioHardwareDestroyProcessTap(tapID)
		return "", 0, 0, errors.New("audiocapture: failed to read process tap UID")
	}

	nsStr := func(s string) objc.ID {
		b := append([]byte(s), 0)
		id := nsString.Send(objc.RegisterName("stringWithUTF8String:"), &b[0])
		runtime.KeepAlive(b)
		return id
	}
	nsBoolTrue := nsNumber.Send(objc.RegisterName("numberWithBool:"), true)
	selSetObjKey := objc.RegisterName("setObject:forKey:")

	subTap := nsDict.Send(objc.RegisterName("dictionary"))
	subTap.Send(selSetObjKey, nsStr(tapUID), nsStr("uid"))
	subTap.Send(selSetObjKey, nsBoolTrue, nsStr("drift"))

	tapsArr := nsMutableArray.Send(objc.RegisterName("array"))
	tapsArr.Send(selAddObj, subTap)

	aggUID = fmt.Sprintf("dev.mygo.audiocapture.tap.%d.%d", time.Now().UnixNano(), tapID)
	aggDict := nsDict.Send(objc.RegisterName("dictionary"))
	aggDict.Send(selSetObjKey, nsStr(aggUID), nsStr("uid"))
	aggDict.Send(selSetObjKey, nsStr("MyGo Audio Capture Tap"), nsStr("name"))
	aggDict.Send(selSetObjKey, nsBoolTrue, nsStr("private"))
	aggDict.Send(selSetObjKey, nsBoolTrue, nsStr("tapautostart"))
	aggDict.Send(selSetObjKey, tapsArr, nsStr("taps"))

	if st := audioHardwareCreateAggregateDev(uintptr(aggDict), &aggID); st != 0 {
		audioHardwareDestroyProcessTap(tapID)
		return "", 0, 0, darwinOSStatusError("AudioHardwareCreateAggregateDevice", st)
	}
	return aggUID, tapID, aggID, nil
}
