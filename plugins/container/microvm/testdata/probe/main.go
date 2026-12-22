//go:build linux

// Command probe is all that is in the image the KVM tests run (kvm_test.go):
// one static program, no shell, no libc, no /etc/passwd. It is the workload,
// and what the tests execute inside of it.
package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func main() {
	if os.Args[0] == "/init" { // started as a VM's first program (TestRealGuestPanic): a kernel panics when that ends
		os.Exit(1)
	}
	do := "serve"
	if len(os.Args) > 1 {
		do = os.Args[1]
	}
	arg := func(i int) string {
		if len(os.Args) > i {
			return os.Args[i]
		}
		return ""
	}
	n, _ := strconv.Atoi(arg(2))
	switch do {
	case "serve":
		serve()
	case "get": // get URL
		c := http.Client{Timeout: 5 * time.Second}
		res, err := c.Get(arg(2)) //nolint:noctx // a test's
		must(err)
		_, err = io.Copy(os.Stdout, res.Body)
		must(err)
	case "vsock":
		vsock()
	case "eat": // eat MIB: use memory for real
		var all [][]byte
		for range n {
			b := make([]byte, 1<<20)
			for i := range b {
				b[i] = byte(i)
			}
			all = append(all, b)
		}
		fmt.Println("ate", len(all), "MiB")
	case "flood": // flood LINES
		for i := range n {
			fmt.Printf("line %07d %s\n", i, strings.Repeat("x", 80))
		}
		fmt.Println("flood done")
		wait()
	case "facts":
		var u unix.Utsname
		must(unix.Uname(&u))
		mem, _ := os.ReadFile("/proc/meminfo")
		status, _ := os.ReadFile("/proc/self/status")
		fmt.Printf("Kernel: %s\nTime: %d\n%s%s", unix.ByteSliceToString(u.Release[:]), time.Now().UnixMilli(), mem, status)
	case "size": // size PATH: of its filesystem, in MiB
		var st unix.Statfs_t
		must(unix.Statfs(arg(2), &st))
		fmt.Println(int64(st.Blocks) * st.Bsize >> 20) //nolint:unconvert // differs by architecture
	case "write": // write PATH TEXT
		must(os.WriteFile(arg(2), []byte(arg(3)), 0o644)) //nolint:gosec // a test's
	case "read":
		b, err := os.ReadFile(arg(2))
		must(err)
		_, _ = os.Stdout.Write(b)
	default:
		must(fmt.Errorf("probe does not know %q", do))
	}
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "probe:", err)
		os.Exit(3)
	}
}

func wait() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGTERM)
	<-ch
	fmt.Println("told to stop")
}

func serve() {
	host, _ := os.Hostname()
	go func() {
		must(http.ListenAndServe(":8080", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { //nolint:gosec // a test's
			fmt.Fprint(w, "this is ", host)
		})))
	}()
	fmt.Println("ready")
	wait()
}

// vsock tries everything a workload could reach over the VM's vsock: kild-init,
// the host, and other VMs. It prints what answered.
func vsock() {
	open := 0
	for _, cid := range []uint32{unix.VMADDR_CID_HYPERVISOR, unix.VMADDR_CID_LOCAL, unix.VMADDR_CID_HOST, 3, 4, 5} {
		for _, port := range []uint32{1, 22, 1024, 1025, 5000, 10000} {
			fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
			must(err)
			// A silent drop would take the kernel's two seconds each.
			_ = unix.SetsockoptTimeval(fd, unix.AF_VSOCK, unix.SO_VM_SOCKETS_CONNECT_TIMEOUT, &unix.Timeval{Usec: 200_000})
			if err := unix.Connect(fd, &unix.SockaddrVM{CID: cid, Port: port}); err == nil {
				// kild-init takes the connection and hangs up on one that is not the host's.
				_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 1})
				_, _ = unix.Write(fd, []byte{2, 0, 0, 0, 0x12, 0})
				b := make([]byte, 64)
				if n, err := unix.Read(fd, b); err == nil && n > 0 || err == unix.EAGAIN { //nolint:errorlint // an errno
					fmt.Printf("open %d:%d (%d bytes, %v)\n", cid, port, n, err)
					open++
				}
			}
			_ = unix.Close(fd)
		}
	}
	fmt.Println("open:", open)
}
