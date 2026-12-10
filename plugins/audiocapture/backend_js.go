//go:build js && wasm

package audiocapture

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"syscall/js"
	"unsafe"
)

// Browsers capture audio via MediaDevices (getUserMedia / getDisplayMedia) and
// an AudioWorkletProcessor that streams interleaved Float32Array chunks to Go
// without blocking the main browser thread.

type jsBackend struct{}

func defaultBackend() Backend { return jsBackend{} }

const captureWorklet = `
class MyGoCapture extends AudioWorkletProcessor {
	constructor(options) {
		super();
		const opts = (options && options.processorOptions) || {};
		this.channels = opts.channels || 1;
		this.chunkFrames = opts.chunkFrames || 512;
		this.buf = new Float32Array(this.chunkFrames * this.channels);
		this.pos = 0;
	}
	process(inputs) {
		const input = inputs[0];
		if (!input || input.length === 0) return true;
		const frames = input[0].length;
		const ch0 = input[0];
		const ch1 = input.length > 1 ? input[1] : ch0;
		for (let i = 0; i < frames; i++) {
			if (this.channels === 1) {
				this.buf[this.pos++] = input.length > 1 ? 0.5 * (ch0[i] + ch1[i]) : ch0[i];
			} else {
				this.buf[this.pos++] = ch0[i];
				this.buf[this.pos++] = ch1[i];
			}
			if (this.pos >= this.buf.length) {
				const out = this.buf;
				this.port.postMessage(out, [out.buffer]);
				this.buf = new Float32Array(this.chunkFrames * this.channels);
				this.pos = 0;
			}
		}
		return true;
	}
}
registerProcessor("mygo-capture", MyGoCapture);
`

func awaitPromise(p js.Value) (js.Value, error) {
	type res struct {
		v   js.Value
		err error
	}
	ch := make(chan res, 1)
	var ok, fail js.Func
	ok = js.FuncOf(func(_ js.Value, args []js.Value) any {
		var v js.Value
		if len(args) > 0 {
			v = args[0]
		}
		ch <- res{v: v}
		return nil
	})
	fail = js.FuncOf(func(_ js.Value, args []js.Value) any {
		msg := "unknown error"
		name := ""
		if len(args) > 0 && !args[0].IsUndefined() && !args[0].IsNull() {
			msg = js.Global().Get("String").Invoke(args[0]).String()
			if n := args[0].Get("name"); n.Type() == js.TypeString {
				name = n.String()
			}
		}
		var err error
		if name == "NotAllowedError" || name == "PermissionDeniedError" {
			err = fmt.Errorf("%w: %s", ErrPermissionDenied, msg)
		} else if name == "NotFoundError" || name == "DevicesNotFoundError" {
			err = fmt.Errorf("%w: %s", ErrNoDevice, msg)
		} else {
			err = fmt.Errorf("audiocapture: %s", msg)
		}
		ch <- res{err: err}
		return nil
	})
	p.Call("then", ok, fail)
	r := <-ch
	ok.Release()
	fail.Release()
	return r.v, r.err
}

func (jsBackend) Devices() ([]Device, error) {
	md := js.Global().Get("navigator").Get("mediaDevices")
	if !md.Truthy() {
		return nil, errors.New("audiocapture: browser has no navigator.mediaDevices")
	}
	list, err := awaitPromise(md.Call("enumerateDevices"))
	if err != nil {
		return nil, err
	}
	n := list.Length()
	devs := make([]Device, 0, n)
	for i := range n {
		item := list.Index(i)
		if item.Get("kind").String() != "audioinput" {
			continue
		}
		id := item.Get("deviceId").String()
		name := item.Get("label").String()
		if name == "" {
			if id == "default" {
				name = "Default Microphone"
			} else {
				name = fmt.Sprintf("Microphone %d", len(devs)+1)
			}
		}
		devs = append(devs, Device{
			ID:        id,
			Name:      name,
			Kind:      KindMicrophone,
			IsDefault: id == "default" || len(devs) == 0,
		})
	}
	return devs, nil
}

type jsCaptureStream struct {
	format  Format
	ctx     js.Value
	stream  js.Value
	node    js.Value
	srcNode js.Value
	onMsg   js.Func

	chunks   chan []float32
	left     []float32
	closedCh chan struct{}
	once     sync.Once
}

func (jsBackend) Open(req StreamRequest) (Stream, error) {
	md := js.Global().Get("navigator").Get("mediaDevices")
	if !md.Truthy() {
		return nil, errors.New("audiocapture: browser has no navigator.mediaDevices")
	}
	acClass := js.Global().Get("AudioContext")
	if !acClass.Truthy() {
		return nil, errors.New("audiocapture: browser has no AudioContext")
	}

	var mediaPromise js.Value
	if req.SystemAudio || req.DeviceID == "system" {
		mediaPromise = md.Call("getDisplayMedia", map[string]any{"audio": true, "video": true})
	} else {
		audioConstraints := map[string]any{
			"channelCount":     req.Format.Channels,
			"sampleRate":       req.Format.SampleRate,
			"echoCancellation": false,
			"noiseSuppression": false,
			"autoGainControl":  false,
		}
		if req.DeviceID != "" && req.DeviceID != "default" {
			audioConstraints["deviceId"] = map[string]any{"exact": req.DeviceID}
		}
		mediaPromise = md.Call("getUserMedia", map[string]any{"audio": audioConstraints})
	}

	mediaStream, err := awaitPromise(mediaPromise)
	if err != nil {
		return nil, err
	}

	stopTracks := func() {
		tracks := mediaStream.Call("getTracks")
		for i := range tracks.Length() {
			tracks.Index(i).Call("stop")
		}
	}

	// For getDisplayMedia, stop any unwanted video tracks immediately.
	if req.SystemAudio || req.DeviceID == "system" {
		vTracks := mediaStream.Call("getVideoTracks")
		for i := range vTracks.Length() {
			vTracks.Index(i).Call("stop")
		}
		if mediaStream.Call("getAudioTracks").Length() == 0 {
			stopTracks()
			return nil, fmt.Errorf("%w: no audio track shared", ErrNoDevice)
		}
	}

	ctx := acClass.New(map[string]any{"sampleRate": req.Format.SampleRate, "latencyHint": "interactive"})
	if !ctx.Get("audioWorklet").Truthy() {
		stopTracks()
		ctx.Call("close")
		return nil, errors.New("audiocapture: browser has no AudioWorklet")
	}

	blob := js.Global().Get("Blob").New([]any{captureWorklet}, map[string]any{"type": "text/javascript"})
	url := js.Global().Get("URL").Call("createObjectURL", blob)
	_, err = awaitPromise(ctx.Get("audioWorklet").Call("addModule", url))
	js.Global().Get("URL").Call("revokeObjectURL", url)
	if err != nil {
		stopTracks()
		ctx.Call("close")
		return nil, err
	}

	actualRate := ctx.Get("sampleRate").Int()
	if actualRate <= 0 {
		actualRate = req.Format.SampleRate
	}
	actualFmt := Format{SampleRate: actualRate, Channels: req.Format.Channels}
	chunkFrames := max(128, actualFmt.FramesForDuration(req.FrameDuration))

	node := js.Global().Get("AudioWorkletNode").New(ctx, "mygo-capture", map[string]any{
		"numberOfInputs":   1,
		"numberOfOutputs":  0,
		"channelCount":     actualFmt.Channels,
		"processorOptions": map[string]any{"channels": actualFmt.Channels, "chunkFrames": chunkFrames},
	})
	srcNode := ctx.Call("createMediaStreamSource", mediaStream)
	srcNode.Call("connect", node)

	s := &jsCaptureStream{
		format:   actualFmt,
		ctx:      ctx,
		stream:   mediaStream,
		node:     node,
		srcNode:  srcNode,
		chunks:   make(chan []float32, 32),
		closedCh: make(chan struct{}),
	}

	s.onMsg = js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) == 0 {
			return nil
		}
		arr := args[0].Get("data")
		n := arr.Length()
		if n <= 0 {
			return nil
		}
		buf := make([]float32, n)
		dstBytes := unsafe.Slice((*byte)(unsafe.Pointer(&buf[0])), n*4)
		srcBytes := js.Global().Get("Uint8Array").New(arr.Get("buffer"), arr.Get("byteOffset"), arr.Get("byteLength"))
		js.CopyBytesToGo(dstBytes, srcBytes)
		select {
		case s.chunks <- buf:
		default:
			// Drop oldest if Go consumer is stalled rather than blocking browser thread.
		}
		return nil
	})
	node.Get("port").Set("onmessage", s.onMsg)
	if strings.EqualFold(ctx.Get("state").String(), "suspended") {
		ctx.Call("resume")
	}
	return s, nil
}

func (s *jsCaptureStream) Format() Format { return s.format }

func (s *jsCaptureStream) Read(dst []float32) (int, error) {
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

func (s *jsCaptureStream) Close() error {
	s.once.Do(func() {
		close(s.closedCh)
		s.node.Get("port").Set("onmessage", js.Null())
		s.srcNode.Call("disconnect")
		s.node.Call("disconnect")
		tracks := s.stream.Call("getTracks")
		for i := range tracks.Length() {
			tracks.Index(i).Call("stop")
		}
		s.ctx.Call("close")
		s.onMsg.Release()
	})
	return nil
}
