package container

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// One save or restore of a workload at a time. The second is told to ask again,
// which core/sandbox does not take for a no.
func TestOneSaveAtATime(t *testing.T) {
	b := &backend{}
	end, err := b.begin("k-a", "one")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.begin("k-a", "two"); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("a second save beside the first: %v", err)
	}
	other, err := b.begin("k-b", "three")
	if err != nil {
		t.Fatal(err)
	}
	other()
	end()
	if end, err = b.begin("k-a", "two"); err != nil {
		t.Fatal(err)
	}
	end()
}

type tendedVM struct {
	VM
	rest *[]string
}

func (v tendedVM) Tend(_ []VMTemplate, rest []string) ([]*containerv1.TemplateState, error) {
	*v.rest = rest
	return nil, nil
}

// A checkpoint is not deleted while it is being written: the end of a save that
// nobody waits for any more would make it again, and no record would name it.
func TestDeleteWhileSaving(t *testing.T) {
	var rest []string
	b := &backend{env: &sdk.Env{StateDir: t.TempDir()}, fl: Flavor{Checkpoints: true, VM: tendedVM{rest: &rest}}}
	dir := b.checkpointDir("half")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, checkpointTpl), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	try := func() (int, error) {
		if _, err := b.TendTemplates(t.Context(), connect.NewRequest(&containerv1.TendTemplatesRequest{})); err != nil {
			t.Fatal(err)
		}
		_, err := b.DeleteCheckpoint(t.Context(), connect.NewRequest(&containerv1.DeleteCheckpointRequest{CheckpointId: "half"}))
		return len(rest), err
	}
	end, err := b.begin("k-a", "half")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := try(); n != 0 || connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("while it is written: %d to delete, %v", n, err)
	}
	end()
	if n, err := try(); n != 1 || err != nil {
		t.Fatalf("afterwards: %d to delete, %v", n, err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("it is still there: %v", err)
	}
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
