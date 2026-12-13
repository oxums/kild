package update

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// Step is where a run is. The order matters: steps from StepSwap on have
// changed the installed binary.
type Step string

const (
	StepPreflight Step = "preflight"
	StepDownload  Step = "download"
	StepVerify    Step = "verify"
	StepStage     Step = "stage"
	StepBackup    Step = "backup"
	StepSwap      Step = "swap"
	StepServer    Step = "server"
	StepAgent     Step = "agent"
	StepRollback  Step = "rollback"
	StepDone      Step = "done"
)

// Phase is the run's outcome so far.
type Phase string

const (
	PhaseRunning    Phase = "running"
	PhaseDone       Phase = "done"
	PhaseFailed     Phase = "failed"      // stopped before changing anything that stays changed
	PhaseRolledBack Phase = "rolled_back" // the new version failed; the previous one is back
)

// LogLine is one human-readable progress line.
type LogLine struct {
	At   time.Time `json:"at"`
	Step Step      `json:"step"`
	Msg  string    `json:"msg"`
	Warn bool      `json:"warn,omitempty"`
}

// Progress of the download.
type Progress struct {
	Done  int64 `json:"done"`
	Total int64 `json:"total,omitempty"`
}

// State is the updater's record of the current or last run. Root keeps it in
// <work>/state.json and mirrors it to <data>/update/status.json for the server.
type State struct {
	ID            string    `json:"id"`
	Action        string    `json:"action" enum:"update,rollback"`
	From          string    `json:"from"`
	To            string    `json:"to,omitempty"`
	Step          Step      `json:"step"`
	Phase         Phase     `json:"phase"`
	PID           int       `json:"pid"`
	RequestedBy   string    `json:"requestedBy,omitempty"`
	StartedAt     time.Time `json:"startedAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
	FinishedAt    time.Time `json:"finishedAt,omitzero"`
	Progress      *Progress `json:"progress,omitempty"`
	Snapshot      string    `json:"snapshot,omitempty" doc:"The pre-update database copy, relative to the data directory."`
	OldSHA        string    `json:"oldSha,omitempty"`
	NewSHA        string    `json:"newSha,omitempty"`
	ServerStopped bool      `json:"serverStopped,omitempty"`
	ServerHealthy bool      `json:"serverHealthy,omitempty"`
	AgentRestart  bool      `json:"agentRestarted,omitempty"`
	Signature     string    `json:"signature,omitempty" enum:"verified,unchecked,off"`
	Log           []LogLine `json:"log"`
	Error         *Error    `json:"error,omitempty"`
}

// Summary is one finished run, for the history list.
type Summary struct {
	ID          string    `json:"id"`
	Action      string    `json:"action"`
	From        string    `json:"from"`
	To          string    `json:"to,omitempty"`
	Phase       Phase     `json:"phase"`
	RequestedBy string    `json:"requestedBy,omitempty"`
	StartedAt   time.Time `json:"startedAt"`
	FinishedAt  time.Time `json:"finishedAt,omitzero"`
	Snapshot    string    `json:"snapshot,omitempty"`
	Error       *Error    `json:"error,omitempty"`
}

// Record is what the updater persists: the current run and recent history.
type Record struct {
	Run     *State    `json:"run,omitempty"`
	History []Summary `json:"history"`
}

const historyMax = 30

func (s *State) summary() Summary {
	return Summary{ID: s.ID, Action: s.Action, From: s.From, To: s.To, Phase: s.Phase, RequestedBy: s.RequestedBy,
		StartedAt: s.StartedAt, FinishedAt: s.FinishedAt, Snapshot: s.Snapshot, Error: s.Error}
}

// Request is what the dashboard asks root to do, written by the server to
// <data>/update/request.json; the <name>-update.path unit starts the
// <name>-update.service oneshot that runs `kild update apply --request`.
type Request struct {
	ID          string         `json:"id"`
	Action      string         `json:"action"` // update | rollback
	Version     string         `json:"version,omitempty"`
	RestoreDB   bool           `json:"restoreDatabase,omitempty"`
	RequestedBy string         `json:"requestedBy"`
	At          time.Time      `json:"at"`
	Settings    map[string]any `json:"settings,omitempty"` // the requestable tunables, as the server resolved them
}

// requestableKeys are the settings a request may carry: tunables of the run,
// never the source or signature policy (see trusted).
func requestableKeys() []string {
	return []string{SetHealthTimeout.Key, SetAgentSettle.Key, SetRestoreDB.Key, SetKeepBackups.Key, SetDiskHeadroom.Key}
}

// RequestSettings resolves the requestable tunables for a request.
func RequestSettings(r *config.Resolver) map[string]any {
	out := map[string]any{}
	for _, k := range requestableKeys() {
		out[k] = r.Resolve(k, config.Instance).Value
	}
	return out
}

// runConfig is the resolver a run reads its tunables from: defaults, then the
// request's values (validated against each Def), then the environment.
func runConfig(req *Request) *config.Resolver {
	file := map[string]any{}
	if req != nil {
		for _, k := range requestableKeys() {
			if v, ok := req.Settings[k]; ok {
				if d, ok := config.Lookup(k); ok {
					if n, err := d.Normalize(v); err == nil {
						file[k] = n
					}
				}
			}
		}
	}
	return config.NewResolver(nil, file)
}

// Files under the data directory the server and root share.
const (
	dirName     = "update"
	requestFile = "update/request.json"
	statusFile  = "update/status.json"
	checkFile   = "update/check.json"
	backupDir   = "backups"
)

// loadRecord reads <work>/state.json; a missing file is an empty record.
func loadRecord(work string) (Record, error) {
	var r Record
	b, err := os.ReadFile(filepath.Join(work, "state.json")) //nolint:gosec // root-owned work dir
	if errors.Is(err, fs.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal(b, &r)
}

func saveRecord(work string, r Record) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	p := filepath.Join(work, "state.json")
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}
