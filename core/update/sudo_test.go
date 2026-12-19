package update

import "testing"

func TestSudoKild(t *testing.T) {
	for _, c := range []struct{ exe, want string }{
		{"/usr/bin/kild", "sudo kild update"},
		{"/usr/local/bin/kild", "sudo /usr/local/bin/kild update"},
		{"/home/ada/.local/bin/kild", "sudo /home/ada/.local/bin/kild update"},
		{"/opt/my kild/kild", "sudo '/opt/my kild/kild' update"},
		{"", "sudo kild update"},
	} {
		if got := sudoKild(c.exe, "update"); got != c.want {
			t.Errorf("sudoKild(%q) = %q, want %q", c.exe, got, c.want)
		}
	}
}
