package container

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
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

type savedVM struct {
	VM
	saved bool
}

func (v savedVM) Saved(string) bool { return v.saved }

// Only a clear no says that the workload runs on, and only then is anything deleted.
func TestSaveFailed(t *testing.T) {
	m := &containerv1.CheckpointRequest{Handle: "k-a", CheckpointId: "sbx-pause-1"}
	for _, c := range []struct {
		saved, runs bool
		err         error
		code        connect.Code
		kept        bool
		want        string
	}{
		{true, false, errors.New("no space left"), connect.CodeUnavailable, true, "could not be put away"},
		{false, true, connect.NewError(connect.CodeAborted, errors.New("busy")), connect.CodeAborted, true, "may still be being written"},
		{false, true, errors.New("the disk is full"), connect.CodeFailedPrecondition, false, "keeps running"},
		{false, false, errors.New("the VM ended"), connect.CodeFailedPrecondition, false, "has ended"},
	} {
		dir := filepath.Join(t.TempDir(), "cp")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		b := &backend{fl: Flavor{VM: savedVM{saved: c.saved}}}
		err := b.saveFailed(m, dir, c.err, func() bool { return c.runs })
		if _, serr := os.Stat(dir); connect.CodeOf(err) != c.code || !strings.Contains(err.Error(), c.want) || (serr == nil) != c.kept {
			t.Errorf("%v: %v, kept %v", c.err, err, serr == nil)
		}
	}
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
