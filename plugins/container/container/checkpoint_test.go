package container

import (
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"
)

// One save or restore of a workload at a time. The second is told to ask again,
// which core/sandbox does not take for a no.
func TestOneSaveAtATime(t *testing.T) {
	b := &backend{}
	end, err := b.begin("k-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.begin("k-a"); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("a second save beside the first: %v", err)
	}
	other, err := b.begin("k-b")
	if err != nil {
		t.Fatal(err)
	}
	other()
	end()
	if end, err = b.begin("k-a"); err != nil {
		t.Fatal(err)
	}
	end()
}

// Only a save the runtime wrote an image for counts as done without its note.
func TestCutOffSave(t *testing.T) {
	dir := t.TempDir()
	if cutOff(dir) || cutOff(filepath.Join(dir, "none")) {
		t.Fatal("nothing was saved here")
	}
	img := filepath.Join(dir, runscImage)
	for _, c := range []struct {
		data string
		want bool
	}{{"", false}, {"memory", true}} {
		if err := os.WriteFile(img, []byte(c.data), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := cutOff(dir); got != c.want {
			t.Errorf("an image of %d bytes: %v", len(c.data), got)
		}
	}
}
