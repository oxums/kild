//go:build linux

// Command probe is all that is in the image the KVM tests run (kvm_test.go):
// one static program, no shell, no libc, no /etc/passwd. It is the workload,
// and what the tests execute inside of it.
package main

import (
	"crypto/rand"
	"fmt"
	"io"
	"net"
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
	case "count": // count PATH: up, ten times a second, there and on its output
		for i := 1; ; i++ {
			must(os.WriteFile(arg(2)+".new", []byte(strconv.Itoa(i)), 0o644)) //nolint:gosec // a test's
			must(os.Rename(arg(2)+".new", arg(2)))                            // whoever reads it never finds it empty
			fmt.Println(i)
			time.Sleep(100 * time.Millisecond)
		}
	case "id": // who this machine is, and what it takes for random
		host, _ := os.Hostname()
		fmt.Println("Host:", host)
		for k, p := range map[string]string{"Machine": "/etc/machine-id", "Boot": "/proc/sys/kernel/random/boot_id", "Uuid": "/proc/sys/kernel/random/uuid", "Env": "/proc/1/environ"} {
			b, _ := os.ReadFile(p)
			fmt.Printf("%s: %s\n", k, strings.TrimSpace(strings.ReplaceAll(string(b), "\x00", " ")))
		}
		f, err := os.Open("/dev/urandom")
		must(err)
		var a, b [16]byte
		_, err = io.ReadFull(f, a[:])
		must(err)
		_, err = unix.Getrandom(b[:], 0)
		must(err)
		fmt.Printf("Urandom: %x\nGetrandom: %x\n", a, b)
		ifs, _ := net.Interfaces()
		for _, i := range ifs {
			as, _ := i.Addrs()
			fmt.Printf("%s: %s %v\n", i.Name, i.HardwareAddr, as)
		}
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

// random comes out of what the kernel shares with a process for it (vDSO), without asking the kernel each time.
func random() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%x", b)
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
	born := random() // in this process's memory: whoever has the same one is a copy of it
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "this is ", host) })
	http.HandleFunc("/born", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, born) })
	http.HandleFunc("/random", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, random()) })
	http.HandleFunc("/dial", func(w http.ResponseWriter, r *http.Request) { // /dial?ADDRESS: opens a connection and waits on it
		c, err := net.DialTimeout("tcp", r.URL.RawQuery, 5*time.Second)
		if err != nil {
			fmt.Fprint(w, err)
			return
		}
		go func() {
			_, err := c.Read(make([]byte, 1))
			fmt.Println("the connection ended:", err)
		}()
		fmt.Fprint(w, "connected")
	})
	go func() { must(http.ListenAndServe(":8080", nil)) }() //nolint:gosec // a test's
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
