package deploy

import (
	"strings"
	"testing"
)

func TestVolumePermHint(t *testing.T) {
	vols := []Mount{{Name: "n8n-data", MountPath: "/home/node/.n8n"}, {Name: "ro", MountPath: "/data", ReadOnly: true}}
	for _, c := range []struct {
		lines []string
		want  string // "" none
	}{
		{[]string{"Initializing n8n process", "Error: EACCES: permission denied, open '/home/node/.n8n/config'"}, "n8n-data"},
		{[]string{"mkdir: can't create directory '/home/node/.n8n': Permission denied"}, "n8n-data"},
		{[]string{"chown: /home/node/.n8n/x: Operation not permitted"}, "n8n-data"},
		{[]string{"open /home/node/.n8nfoo/x: permission denied"}, ""}, // another path that only starts the same
		{[]string{"open /data/x: permission denied"}, ""},              // a read-only mount: nothing to fix
		{[]string{"listen tcp :80: bind: permission denied"}, ""},      // not a volume
		{[]string{"wrote /home/node/.n8n/config", "all good"}, ""},     // no error
	} {
		got := volumePermHint(c.lines, vols)
		if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, "volume "+c.want+" at") {
			t.Errorf("%q: hint %q, want it to name %q", c.lines, got, c.want)
		}
		if got != "" && !strings.Contains(got, "kild volumes fix-permissions") {
			t.Errorf("hint %q has no command", got)
		}
	}
}
