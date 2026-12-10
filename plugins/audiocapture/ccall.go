//go:build (darwin && !ios) || (linux && !android && (amd64 || arm64))

package audiocapture

import "github.com/ebitengine/purego"

// cCaller calls a C function pointer with up to 6 integer/pointer arguments
// without heap allocations on the hot path.
type cCaller struct{ args [6]uintptr }

func cFunc(lib uintptr, name string) uintptr {
	fn, err := purego.Dlsym(lib, name)
	if err != nil {
		panic(err)
	}
	return fn
}

func (c *cCaller) call(fn uintptr, args ...uintptr) uintptr {
	if len(args) > len(c.args) {
		panic("audiocapture: too many arguments to cCaller.call")
	}
	n := copy(c.args[:], args)
	r, _, _ := purego.SyscallN(fn, c.args[:n]...)
	return r
}
