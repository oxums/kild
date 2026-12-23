//go:build linux || darwin || freebsd || windows

// Package nativelib opens a native component's library. It is apart from
// nativeshim because of purego, which only kild-shim may link: the server uses
// nativeshim too, for components in WebAssembly.
package nativelib

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/lu2000luk/kild/core/component/nativeshim"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// ABIVersion is the C ABI this shim speaks.
const ABIVersion = 1

// Env is what the library's kild_v1_init receives, as JSON.
type Env struct {
	InstanceID string `json:"instanceId"`
	StateDir   string `json:"stateDir"`
	LogLevel   string `json:"logLevel"`
}

// Main runs the shim for the library at path, in process mode. It never returns.
func Main(path string, logLevel string) {
	sdk.Main(func(env *sdk.Env) (*sdk.Plugin, error) {
		lib, err := Open(path, Env{InstanceID: env.InstanceID, StateDir: env.StateDir, LogLevel: logLevel})
		if err != nil {
			return nil, err
		}
		return nativeshim.NewPlugin(context.Background(), lib)
	})
}

// lib is a library loaded with purego (dlopen without cgo; LoadLibrary on Windows).
type lib struct {
	path     string
	call     func(method string, req *byte, reqLen uintptr, resp **byte, respLen *uintptr) int32
	free     func(buf *byte, n uintptr)
	shutdown func()
	serial   *sync.Mutex // nil when the library says call is thread-safe
	once     sync.Once
}

// Open loads the library at path, checks its ABI version and runs its init.
func Open(path string, env Env) (nativeshim.Library, error) {
	h, err := dlopen(path)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w. Check that it is built for this OS and architecture and that the libraries it links are installed", path, err)
	}
	sym := func(name string, fptr any, required bool) error {
		addr, err := dlsym(h, name)
		if err != nil || addr == 0 {
			if required {
				return fmt.Errorf("%s does not export %s: build it against sdk/native/kild_component.h", path, name)
			}
			return nil
		}
		purego.RegisterFunc(fptr, addr)
		return nil
	}
	var abi func() uint32
	if err := sym("kild_abi_version", &abi, true); err != nil {
		return nil, err
	}
	if v := abi(); v != ABIVersion {
		return nil, fmt.Errorf("%s speaks Kild native ABI %d; this kild-shim speaks %d. Rebuild it against this release's kild_component.h, or use a matching Kild", path, v, ABIVersion)
	}
	l := &lib{path: path, serial: &sync.Mutex{}}
	if err := sym("kild_v1_call", &l.call, true); err != nil {
		return nil, err
	}
	if err := sym("kild_v1_free", &l.free, true); err != nil {
		return nil, err
	}
	var flags func() uint32
	_ = sym("kild_v1_flags", &flags, false)
	if flags != nil && flags()&1 != 0 {
		l.serial = nil
	}
	_ = sym("kild_v1_shutdown", &l.shutdown, false)
	var initFn func(env *byte, n uintptr) int32
	_ = sym("kild_v1_init", &initFn, false)
	if initFn != nil {
		b, _ := json.Marshal(env)
		if code := initFn(&b[0], uintptr(len(b))); code != 0 {
			return nil, fmt.Errorf("%s: kild_v1_init returned %d", path, code)
		}
	}
	return l, nil
}

// Call runs the C call on its own goroutine so ctx can end the wait; a call
// that never returns leaves the shim unhealthy and the host restarts it.
func (l *lib) Call(ctx context.Context, method string, req []byte) ([]byte, error) {
	type result struct {
		out  []byte
		code int32
	}
	ch := make(chan result, 1)
	go func() {
		if l.serial != nil {
			l.serial.Lock()
			defer l.serial.Unlock()
		}
		var reqPtr *byte
		if len(req) > 0 {
			reqPtr = &req[0]
		}
		var resp *byte
		var n uintptr
		code := l.call(method, reqPtr, uintptr(len(req)), &resp, &n)
		var out []byte
		if resp != nil {
			out = bytes.Clone(unsafe.Slice(resp, n))
			l.free(resp, n)
		}
		ch <- result{out, code}
	}()
	select {
	case r := <-ch:
		if r.code != 0 {
			return nil, nativeshim.StatusError(r.code, r.out)
		}
		return r.out, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("%s: %s did not return: %w", l.path, method, ctx.Err())
	}
}

func (l *lib) Close() {
	l.once.Do(func() {
		if l.shutdown != nil {
			l.shutdown()
		}
	})
}
