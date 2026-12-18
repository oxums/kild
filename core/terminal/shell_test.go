package terminal

import (
	"slices"
	"testing"
	"time"
)

func TestParseShells(t *testing.T) {
	passwd := "root:x:0:0:root:/root:/bin/zsh\napp:x:1000:1000::/home/app:/usr/bin/fish\nnobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin\n"
	fb := []string{"/bin/bash", "/bin/ash", "/bin/sh"}
	for _, c := range []struct {
		name, out string
		want      []string
	}{
		{"root's login shell first, then $SHELL", "0\nSHELL=/bin/bash\n" + passwd, []string{"/bin/zsh", "/bin/bash", "/bin/ash", "/bin/sh"}},
		{"the user it runs as", "1000\nSHELL=\n" + passwd, []string{"/usr/bin/fish", "/bin/bash", "/bin/ash", "/bin/sh"}},
		{"nologin is skipped", "65534\nSHELL=/bin/ash\n" + passwd, []string{"/bin/ash", "/bin/bash", "/bin/sh"}},
		{"no passwd entry: $SHELL", "4242\nSHELL=/bin/zsh\n" + passwd, []string{"/bin/zsh", "/bin/bash", "/bin/ash", "/bin/sh"}},
		{"no id: passwd is not guessed", "SHELL=\n" + passwd, fb},
		{"nothing printed", "", fb},
		{"CRLF and a relative $SHELL", "0\r\nSHELL=zsh\r\nroot:x:0:0:root:/root:/bin/false\r\n", fb},
		{"an unexpanded $SHELL (a fake shell)", "0\n\"SHELL=$SHELL\"\nroot:x:0:0::/root:/bin/bash\n", []string{"/bin/bash", "/bin/ash", "/bin/sh"}},
	} {
		if got := ParseShells(c.out, fb); !slices.Equal(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestShellCache(t *testing.T) {
	var c shellCache
	now := time.Now()
	wl := &Workload{BackendID: "c1", Replica: Replica{Handle: "h", StartedMs: 1}}
	k := shellKey(wl)
	if c.get(k, time.Hour, now) != "" {
		t.Fatal("empty cache answered")
	}
	c.put(k, "/bin/zsh", time.Hour, now)
	if got := c.get(k, time.Hour, now.Add(time.Minute)); got != "/bin/zsh" {
		t.Fatalf("cached %q", got)
	}
	restarted := &Workload{BackendID: "c1", Replica: Replica{Handle: "h", StartedMs: 2}}
	if shellKey(restarted) == k || c.get(shellKey(restarted), time.Hour, now) != "" {
		t.Fatal("a restarted container reused the old shell")
	}
	if c.get(k, time.Hour, now.Add(2*time.Hour)) != "" {
		t.Fatal("an expired entry answered")
	}
	c.put(k, "/bin/zsh", time.Hour, now)
	c.forget(k)
	if c.get(k, time.Hour, now) != "" {
		t.Fatal("forget kept it")
	}
	c.put(k, "/bin/zsh", 0, now) // terminal.shell_cache 0: never kept
	if c.get(k, 0, now) != "" {
		t.Fatal("ttl 0 cached")
	}
}
