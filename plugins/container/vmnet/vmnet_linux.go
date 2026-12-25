package vmnet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/lu2000luk/kild/plugins/hostreq"
)

// In runs f on a thread that joined the network namespace at path. What f
// starts inherits it. The thread is never used again, so nothing else ever
// runs in that namespace.
func In(path string, f func() error) error {
	ch := make(chan error, 1)
	go func() {
		runtime.LockOSThread() // never unlocked: the runtime retires the thread
		fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			ch <- &os.PathError{Op: "open", Path: path, Err: err}
			return
		}
		err = unix.Setns(fd, unix.CLONE_NEWNET)
		_ = unix.Close(fd)
		if err != nil {
			ch <- fmt.Errorf("join the network namespace %s: %w", path, err)
			return
		}
		ch <- f()
	}()
	return <-ch
}

// Tool runs ip or nft and answers its output.
func Tool(ctx context.Context, stdin, name string, args ...string) ([]byte, error) {
	c := exec.CommandContext(ctx, name, args...)
	c.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	switch {
	case errors.Is(err, exec.ErrNotFound):
		fix := hostreq.IPRoute.Fix()
		if name == "nft" {
			fix = hostreq.NFTables.Fix()
		}
		return nil, fmt.Errorf("%s is missing on this machine. %s", name, fix)
	case err != nil:
		return nil, fmt.Errorf("`%s %s` failed (%w): %s", name, strings.Join(args, " "), err, Printable(stderr.String(), 600))
	}
	return out, nil
}

// Read finds the interface that the network component made in this thread's
// namespace; one named tap is not it.
func Read(tap string) (*Link, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list the workload's network interfaces: %w", err)
	}
	var n *Link
	for _, i := range ifs {
		if i.Flags&net.FlagLoopback != 0 || i.Name == tap || len(i.HardwareAddr) != 6 {
			continue
		}
		this := &Link{Dev: i.Name, MAC: i.HardwareAddr.String(), MTU: i.MTU}
		own := false
		as, err := i.Addrs()
		if err != nil {
			return nil, fmt.Errorf("read the addresses of %s: %w", i.Name, err)
		}
		for _, a := range as {
			p, err := netip.ParsePrefix(a.String())
			if err == nil {
				this.Addresses = append(this.Addresses, netip.PrefixFrom(p.Addr().Unmap(), p.Bits()))
				own = own || !p.Addr().IsLinkLocalUnicast()
			}
		}
		if n == nil || own {
			n = this
		}
		if own { // not the cable's other end, which c/microvm's probe has in the same namespace
			break
		}
	}
	if n == nil {
		return nil, errors.New("the workload's network namespace has no interface: its network was detached. Redeploy the service, which attaches it again")
	}
	return n, nil
}
