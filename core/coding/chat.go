package coding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/store"
)

// Talking to a workspace (D457). What is said while its agent works steers it:
// the agent reads it at its next step, after the tools that run now, and goes
// on. An answer can be stopped, and one that fails is the end of that answer,
// not of the workspace.
//
// What the agent has not read yet waits in line. All of the line is read at
// once, in the order it was said: at each step, and where an answer begins.
//
// The line is a record of its own: whoever works on a task saves its own copy
// of the task, and would undo what others put there meanwhile.

var SetQueue = config.NewInt("coding.queue.max", 20, config.Range(1, 1000), scoped, config.GroupOf("Coding"), config.IsAdvanced(),
	config.Desc("Unread messages", "Messages that may wait in a coding workspace until its agent reads them, which it does at its next step."))

const queueKind = "coding.queue"

// CodeStopped is the code of the note that ends an answer somebody stopped.
const CodeStopped = "stopped"

// CodeNotOpened is the code of the error that kept a workspace's pull request
// from opening. Its agent was not asked, so telling it to try again helps nobody.
const CodeNotOpened = "pull_request"

const waitsForSlot = "Waiting for a free slot (coding.max_concurrent)."

// errNotInLine is what somebody hears who takes a message back too late.
var errNotInLine = fmt.Errorf("%w: that message does not wait any more: the agent has it already, or somebody removed it", store.ErrNotFound)

// errGone is the end of a workspace: there is no sandbox to go on in.
var errGone = errors.New("start the task again")

// errStopped is why an answer has to end when its task is not cancelled.
var errStopped = errors.New("somebody stopped it")

// QueuedMessage was sent to a workspace, and its agent has not read it yet.
type QueuedMessage struct {
	ID   string    `json:"id" doc:"msg_… id."`
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

// Queue lists the messages that the agent of a workspace has not read yet, in the order they were said.
func (s *Service) Queue(ctx context.Context, id string) ([]QueuedMessage, error) {
	q := []QueuedMessage{}
	rec, err := s.Store.GetRecord(ctx, queueKind, id)
	if err == nil {
		err = json.Unmarshal(rec.Data, &q)
	} else if errors.Is(err, store.ErrNotFound) {
		err = nil
	}
	return q, err
}

// putQueue is the write that leaves q waiting for r.
func putQueue(ctx context.Context, r *record, q []QueuedMessage) func(store.Tx) error {
	return func(tx store.Tx) error {
		data, err := json.Marshal(q)
		if err != nil {
			return err
		}
		if len(q) == 0 {
			if err = tx.DeleteRecord(ctx, queueKind, r.ID); errors.Is(err, store.ErrNotFound) {
				return nil // nothing was in line
			}
		} else {
			err = tx.PutRecord(ctx, &store.Record{Kind: queueKind, ID: r.ID, Scope: "environment", ScopeID: r.EnvironmentID, Data: data})
		}
		if err != nil {
			return err
		}
		return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(r.EnvironmentID), "coding.task.queue", r.ID, map[string]any{"queue": q}))
	}
}

// Send says something to a workspace. One that waits answers at once, and one
// at work reads it at its next step. now stops what the agent does, so that it
// reads all that waits at once, also without anything new to say.
func (s *Service) Send(ctx context.Context, env Env, id, text string, now bool) (*CodingTask, error) {
	text = strings.TrimSpace(strings.ToValidUTF8(text, "\uFFFD"))
	if text == "" && !now {
		return nil, fmt.Errorf("%w: the message is empty", store.ErrInvalid)
	}
	defer s.flip(id)()
	r, err := s.load(ctx, id)
	if err != nil {
		return nil, err
	}
	switch {
	case r.Headless:
		return nil, fmt.Errorf("%w: a headless task takes no messages; start a workspace (headless false) to talk to the agent", store.ErrInvalid)
	case r.State == StateProposing:
		return nil, fmt.Errorf("%w: the workspace's pull request is being opened, and an open one ends the workspace. If it does not open, send the message again", store.ErrConflict)
	case Terminal(r.State):
		return nil, fmt.Errorf("%w: the workspace is %s, so it takes no more messages. Start a new task", store.ErrConflict, r.State)
	}
	q, err := s.Queue(ctx, id)
	if err != nil {
		return nil, err
	}
	if most := SetQueue.Get(s.Config, env.chain()); text != "" && len(q) >= most && r.State != StateIdle {
		return nil, fmt.Errorf("%w: %d messages wait already, as many as may (coding.queue.max). Wait until the agent reads them, or remove one", store.ErrConflict, len(q))
	}
	m := QueuedMessage{ID: newID("msg"), Text: text, At: time.Now().UTC()}
	if text != "" {
		q = append(q, m)
	}
	if r.Parked {
		all, err := s.asks(ctx, id)
		if err != nil {
			return nil, err
		}
		if len(waiting(all)) == 0 { // all is answered, and it could not go on then
			var said []QueuedMessage
			if text != "" {
				said = append(said, m)
				closes(all, "") // the user went on, so a no can be asked again
			}
			if err := s.goOn(ctx, env, r, all, said...); err != nil {
				return nil, err
			}
			return &r.CodingTask, nil
		}
	}
	switch {
	case len(q) == 0: // all was read a moment ago
		return &r.CodingTask, nil
	case r.State == StateIdle || r.Parked && r.Step == "": // or it asks for a host, and hears this instead of the answer
		drops := s.drops(ctx, r, "")
		r.Parked = false
		if err := s.answer(ctx, env, r, q, drops...); err != nil {
			return nil, err
		}
		s.lets(id)
		return &r.CodingTask, nil
	}
	j := s.at(id)
	if text != "" {
		writes := []func(store.Tx) error{putQueue(ctx, r, q)}
		if r.Step == "" {
			writes = append(writes, s.drops(ctx, r, "")...)
		}
		if err := s.Store.Tx(ctx, func(tx store.Tx) error {
			for _, write := range writes {
				if err := write(tx); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
		if j != nil {
			j.ring() // who waits for an answer reads this instead
		}
	}
	switch {
	case j == nil:
	case j.over: // it was stopped and still ends: a moment later this would be answered at once
		j.next = true
	case now && r.State == StateWorking:
		j.end(true)
	case text != "" && j.fx != nil:
		j.fx.steer(m)
	}
	return &r.CodingTask, nil
}

// DropMessage takes a message that the agent has not read back.
func (s *Service) DropMessage(ctx context.Context, id, message string) error {
	unlock := s.flip(id)
	var run *fxRun
	if j := s.at(id); j != nil {
		run = j.fx
	}
	unlock()
	if run != nil && run.takeBack(ctx, message) { // not under flip: fx may be about to read it
		return errNotInLine
	}
	defer s.flip(id)()
	r, err := s.load(ctx, id)
	if err != nil {
		return err
	}
	q, err := s.Queue(ctx, id)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(q, func(m QueuedMessage) bool { return m.ID == message })
	if i < 0 {
		return errNotInLine
	}
	return s.Store.Tx(ctx, putQueue(ctx, r, slices.Delete(q, i, i+1)))
}

// StopAnswer ends what a workspace's agent does now. The files stay as they
// are, and the workspace waits; so do the messages in line.
func (s *Service) StopAnswer(ctx context.Context, id string) (*CodingTask, error) {
	defer s.flip(id)()
	r, err := s.load(ctx, id)
	if err != nil {
		return nil, err
	}
	switch {
	case r.Headless:
		return nil, fmt.Errorf("%w: a headless task cannot go on after a stop: cancel it instead", store.ErrInvalid)
	case r.State == StateIdle: // it was faster
		return &r.CodingTask, nil
	case r.State != StateWorking && (r.State != StateAsking || r.Step != ""):
		return nil, fmt.Errorf("%w: the workspace is %s, and only an agent at work can be stopped. Cancel the task to end it", store.ErrConflict, r.State)
	}
	drops := s.drops(ctx, r, "")
	if j := s.at(id); j != nil && !r.Parked { // its own end saves it (finish)
		if len(drops) > 0 {
			if err := s.Store.Tx(ctx, drops[0]); err != nil {
				return nil, err
			}
		}
		j.end(false)
		r.Message = "Stopping."
		return &r.CodingTask, nil
	}
	r.State, r.Message, r.Parked = StateIdle, "Stopped.", false // nobody works on it: it asks for a host, or its last end could not be saved
	if err := s.save(ctx, r, drops...); err != nil {
		return nil, err
	}
	s.lets(id)
	return &r.CodingTask, nil
}

// answer lets the agent answer q, which is all that waits in line. also is what belongs to the same change. The caller holds flip.
func (s *Service) answer(ctx context.Context, env Env, r *record, q []QueuedMessage, also ...func(store.Tx) error) error {
	was := r.CodingTask
	r.State, r.Reason, r.Message = StateWorking, "", ""
	if len(s.slots) == cap(s.slots) && !s.AtWork(r.ID) { // the slot of the answer before is about to be free
		r.Message = waitsForSlot
	}
	if err := s.reads(ctx, r, q, nil, also...); err != nil {
		r.CodingTask = was
		return err
	}
	s.spawn(r.ID, env, r.Left, func(ctx context.Context) { s.work(ctx, env, r.ID) })
	return nil
}

// reads puts said into the conversation and leaves rest in line, in one write. The caller holds flip.
func (s *Service) reads(ctx context.Context, r *record, said, rest []QueuedMessage, also ...func(store.Tx) error) error {
	events, messages := r.Events, r.Messages
	for _, m := range said {
		r.Events = append(r.Events, ai.LoopEvent{Type: "user", Text: m.Text, At: time.Now()})
		r.hears(m.Text)
	}
	shown := r.Events[len(events):]
	if err := s.save(ctx, r, append(also, putQueue(ctx, r, append([]QueuedMessage{}, rest...)))...); err != nil {
		r.Events, r.Messages = events, messages
		return err
	}
	for _, e := range shown {
		s.show(r, e)
	}
	return nil
}

// reads gives the agent at work what waits in line, or those that it has read already: which. The caller holds flip.
func (t *transcript) reads(which func(QueuedMessage) bool) (said []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	ends := t.ctx.Err() != nil
	if t.done || ends && (which == nil || errors.Is(context.Cause(t.ctx), context.Canceled)) { // what waits goes on waiting
		return nil
	}
	ctx := context.WithoutCancel(t.ctx)
	q, err := t.s.Queue(ctx, t.r.ID)
	var now, rest []QueuedMessage
	for _, m := range q {
		if which == nil || which(m) {
			now, said = append(now, m), append(said, m.Text)
		} else {
			rest = append(rest, m)
		}
	}
	if err == nil && len(now) > 0 {
		err = t.s.reads(ctx, t.r, now, rest)
	}
	if err != nil { // they stay in line, for the next answer
		t.s.Log.Warn("coding: messages that a workspace's agent reads", "task", t.r.ID, "err", err)
		return nil
	}
	t.r.due = t.r.due || ends && len(now) > 0
	return said
}

// hears adds to what the user said to the agent, before anybody works on it: whatever happens then, the next answer
// knows it. What the task is comes first.
func (r *record) hears(text string) {
	said := []string{text}
	if len(r.Messages) == 0 {
		task := fmt.Sprintf("Repository: %s\nBranch: %s\n\nTask:\n%s", r.Repository, firstNonEmpty(r.BaseBranch, "(default)"), r.Prompt)
		if r.origin != nil && r.origin.Attachment != "" {
			task += "\n\n" + r.origin.Attachment
		}
		said = []string{task, text}
	}
	for _, text := range said {
		if text != "" {
			b, _ := protojson.Marshal(ai.UserText(strings.ToValidUTF8(text, "\uFFFD")))
			r.Messages = append(r.Messages, b)
		}
	}
}

// lost says that a task's sandbox is gone for good, as Get tells of it; nil: it is not, or nobody can say.
func lost(sb *sandbox.Sandbox, err error) error {
	switch {
	case isNotFound(err):
		return fmt.Errorf("the sandbox of this task was deleted, and its files with it (by somebody, by its timeout, see sandbox.timeout_action, or after sandbox.paused_retention): %w", errGone)
	case err == nil && (sb.State == sandbox.StateStopped || sb.State == sandbox.StateFailed || sb.State == sandbox.StateLost):
		return fmt.Errorf("the sandbox of this task does not run any more, and nothing can reach its files (it is %s. %s): %w", sb.State, sb.Message, errGone)
	}
	return nil
}

// awake gets a task's sandbox ready to work in. One where nobody said anything for a while is paused.
func (s *Service) awake(ctx context.Context, r *record) error {
	sb, err := s.Sandboxes.Get(ctx, r.SandboxID)
	if gone := lost(sb, err); gone != nil {
		return gone
	} else if err != nil || sb.State == sandbox.StateRunning {
		return nil // what is wrong, the first command says
	}
	s.step(ctx, r, r.State, "Waking the sandbox.")
	if err := s.wake(ctx, r); err != nil {
		return fmt.Errorf("could not resume the workspace's sandbox: %w", err)
	}
	return nil
}

// next lets the agent answer what waits in line, or was read as it stopped, and reports whether there was anything.
// The caller holds flip.
func (s *Service) next(ctx context.Context, env Env, r *record) bool {
	q, err := s.Queue(ctx, r.ID)
	due := len(q) > 0 || r.due
	if err == nil && due {
		err = s.answer(ctx, env, r, q)
	}
	if err != nil { // it stays in line
		s.Log.Warn("coding: the next message of a workspace", "task", r.ID, "err", err)
	}
	return err == nil && due
}

// tell writes Kild's word on how an answer or a task ended into the transcript.
func (s *Service) tell(r *record, e ai.LoopEvent) {
	e.At = time.Now()
	r.Events = append(r.Events, e)
	s.show(r, e)
}

// fails ends a task as failed. In a workspace whose checkout is there only the
// answer failed (or the pull request did not open): the next message goes on.
func (s *Service) fails(r *record, reason string, e ai.LoopEvent) {
	goesOn := !r.Headless && (r.State == StateWorking || r.State == StateProposing)
	if goesOn && r.State == StateProposing {
		e.Code = CodeNotOpened
	}
	r.State, r.Reason, r.Message = StateFailed, reason, e.Text
	if goesOn {
		r.State = StateIdle
	}
	s.tell(r, e)
}
