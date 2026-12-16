// Package nativetest builds a real native component library and kild-shim
// for tests (D99): core/component/nativeshim and test/parity use it.
package nativetest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const cSource = `#include <stdlib.h>
#include <string.h>
#include "kild_component.h"

static const uint8_t info[] = {%s};

static int contains(const uint8_t *b, size_t n, const char *s) {
	size_t m = strlen(s);
	for (size_t i = 0; i + m <= n; i++) if (memcmp(b + i, s, m) == 0) return 1;
	return 0;
}

static int32_t answer(const void *data, size_t n, uint8_t **resp, size_t *resp_len) {
	*resp = malloc(n ? n : 1);
	memcpy(*resp, data, n);
	*resp_len = n;
	return KILD_OK;
}

KILD_EXPORT uint32_t kild_abi_version(void) { return KILD_ABI_VERSION; }

KILD_EXPORT int32_t kild_v1_call(const char *method, const uint8_t *req, size_t req_len, uint8_t **resp, size_t *resp_len) {
	*resp = NULL; *resp_len = 0;
	if (strcmp(method, "/kild.component.v1.ComponentService/GetInfo") == 0) return answer(info, sizeof info, resp, resp_len);
	if (strcmp(method, "/kild.component.v1.ComponentService/Configure") == 0) return KILD_OK;
	if (strcmp(method, "/kild.component.v1.ComponentService/TestConfig") == 0 && req && contains(req, req_len, "\"crash\":true")) {
		volatile int *p = NULL;
		*p = 42; /* a real segfault inside the library */
	}
	answer("not offered", 11, resp, resp_len);
	return KILD_UNIMPLEMENTED;
}

KILD_EXPORT void kild_v1_free(uint8_t *buf, size_t len) { (void)len; free(buf); }
`

// headerDir finds sdk/native (kild_component.h) from this source file.
func headerDir(t testing.TB) string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("nativetest: cannot locate its own source")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "..", "sdk", "native")
}

// Compiler is the C compiler tests use: $CC, cc, gcc or clang; empty when none.
func Compiler() string {
	for _, c := range []string{os.Getenv("CC"), "cc", "gcc", "clang"} {
		if c == "" {
			continue
		}
		if p, err := exec.LookPath(c); err == nil {
			return p
		}
	}
	return ""
}

// LibName is the file name of a library called base on this OS.
func LibName(base string) string {
	switch runtime.GOOS {
	case "windows":
		return base + ".dll"
	case "darwin":
		return "lib" + base + ".dylib"
	}
	return "lib" + base + ".so"
}

// Build compiles a tiny C component library (GetInfo answers info; Configure
// succeeds; TestConfig with {"crash":true} segfaults; everything else is
// Unimplemented) and kild-shim into a temp dir. It skips the test when no C
// compiler exists, saying why.
func Build(t testing.TB, info []byte) (lib, shim string) {
	t.Helper()
	if testing.Short() {
		t.Skip("builds a C library and kild-shim")
	}
	cc := Compiler()
	if cc == "" {
		t.Skip("no C compiler (cc, gcc or clang; or set CC): the native library cannot be built here; TestShimProtocolWithAGoStandIn covers the shim's protocol")
	}
	dir := t.TempDir()
	hex := make([]string, len(info))
	for i, b := range info {
		hex[i] = fmt.Sprintf("0x%02x", b)
	}
	src := filepath.Join(dir, "hello.c")
	if err := os.WriteFile(src, []byte(fmt.Sprintf(cSource, strings.Join(hex, ","))), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{"-shared", "-O1", "-I", headerDir(t), "-o"}
	switch runtime.GOOS {
	case "windows":
		args = append([]string{"-static-libgcc"}, args...)
	case "darwin":
		args = append([]string{"-dynamiclib"}, args...)
	default:
		args = append([]string{"-fPIC"}, args...)
	}
	lib = filepath.Join(dir, LibName("hello"))
	cmd := exec.Command(cc, append(args, lib, src)...)
	// The compiler's own folder first: MSYS2's cc1 exits silently when another tool's DLLs come first in PATH.
	cmd.Env = append(os.Environ(), "PATH="+filepath.Dir(cc)+string(os.PathListSeparator)+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", cc, err, out)
	}
	shim = filepath.Join(dir, "kild-shim")
	if runtime.GOOS == "windows" {
		shim += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", shim, "github.com/lu2000luk/kild/cmd/kild-shim").CombinedOutput(); err != nil {
		t.Fatalf("build kild-shim: %v\n%s", err, out)
	}
	return lib, shim
}
