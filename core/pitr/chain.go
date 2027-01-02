package pitr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Record kinds (store.Record), both scoped to the environment.
const (
	KindConfig = "pitr"
	KindChain  = "pitr.chain"
)

// Config is one database's switch. Its record id is <environment>:<resource>.
type Config struct {
	ProjectID     string `json:"projectId"`
	EnvironmentID string `json:"environmentId"`
	ResourceID    string `json:"resourceId"`
	Name          string `json:"name"`
	Enabled       bool   `json:"enabled"`
	WindowMs      int64  `json:"windowMs,omitempty"` // 0 = pitr.window
	DestinationID string `json:"destinationId"`
	ChainID       string `json:"chainId,omitempty"` // the open chain
	// Keeps are the values of max_slot_wal_keep_size, in MB, that Kild gave this
	// database, newest last. Another value is the user's own. All of them count:
	// a crash, or an older copy of the volume, can bring an earlier one back.
	Keeps []int64 `json:"keeps,omitempty"`
	// DropSlots are slots Kild made and still has to remove from the database.
	DropSlots []string `json:"dropSlots,omitempty"`
	Lagging   bool     `json:"lagging,omitempty"`   // people were told
	BaseFails int      `json:"baseFails,omitempty"` // base backups failed in a row
}

func confID(envID, resID string) string { return envID + ":" + resID }

func (c *Config) id() string { return confID(c.EnvironmentID, c.ResourceID) }

// Chain is one unbroken run of log: one cluster, one slot, one start, and one
// timeline until a group fails over. Everything of it lives under Prefix, so two restores of one database
// (same system identifier, both on timeline 2) never write the same object.
type Chain struct {
	ID            string `json:"id"`
	ProjectID     string `json:"projectId"`
	EnvironmentID string `json:"environmentId"`
	ResourceID    string `json:"resourceId"`
	Name          string `json:"name"`
	DestinationID string `json:"destinationId"`
	Prefix        string `json:"prefix"`
	Slot          string `json:"slot"`

	SystemID    string `json:"systemId"`
	Timeline    uint32 `json:"timeline"`        // the one that is archived now
	Forks       []Fork `json:"forks,omitempty"` // the timelines before it, oldest first; the last may be the one now, with log left to read
	Major       int    `json:"major"`
	SegmentSize int64  `json:"segmentSize"`
	VolumeKey   string `json:"volumeKey"`
	// Volumes it was on before that one, as the archive of a group.
	Past  []string `json:"past,omitempty"`
	Group bool     `json:"group,omitempty"` // it was a high-availability group: the volume changes with the primary

	Start LSN `json:"start"`
	// KeepFrom is where the kept log begins; retention moves it before it
	// deletes, so pieces it did not get to are never mistaken for a hole.
	KeepFrom LSN `json:"keepFrom"`
	End      LSN `json:"end"` // archived up to here
	// CoveredAt is the newest moment the archive can restore: every commit
	// acknowledged before it lies before End.
	CoveredAt time.Time `json:"coveredAt"`
	// CoveredPos was reached before CoveredAt, see piece.Pos: that moment goes on while nothing is written, and then
	// no piece says it. Zero: not known.
	CoveredPos LSN      `json:"coveredPos,omitempty"`
	Cuts       []Cut    `json:"cuts,omitempty"` // oldest first
	Gone       []string `json:"gone,omitempty"` // base backups whose object is not at the destination
	Bytes      int64    `json:"bytes"`          // of log archived, before compression

	// SeenAt is what CoveredAt was before a wrong clock made it doubtful. No
	// moment is offered for it; it only says how recent the archive is.
	SeenAt    time.Time  `json:"seenAt,omitzero"`
	StartedAt time.Time  `json:"startedAt"`
	EndedAt   *time.Time `json:"endedAt,omitempty"`
	EndCode   string     `json:"endCode,omitempty"`
	EndReason string     `json:"endReason,omitempty"`
}

// Cut is a stretch of time inside an archive that it can't restore, though it
// goes on after it. From and To themselves can be restored.
type Cut struct {
	From   time.Time `json:"from"`
	To     time.Time `json:"to,omitzero"` // zero: up to the archive's end
	Code   string    `json:"code"`        // clock_jumped | archive_hole | failover
	Reason string    `json:"reason"`
	// The log that is missing at the destination; zero when the clock jumped.
	Start LSN `json:"start,omitempty"`
	End   LSN `json:"end,omitempty"`
	// Maybe: Kild was not running then, and only a clock that turns out to be
	// wrong makes it count.
	Maybe bool `json:"maybe,omitempty"`
}

// addCut keeps the cuts in order.
func (c *Chain) addCut(x Cut) {
	c.Cuts = append(slices.Clone(c.Cuts), x)
	slices.SortStableFunc(c.Cuts, func(a, b Cut) int { return a.From.Compare(b.From) })
}

// distrust takes back what the archive says about moments its clock had wrong:
// it was set back by back and reads now. Commits from before that carry times
// that are still to come, and Postgres stops at the first of them.
func (c *Chain) distrust(now time.Time, back time.Duration) {
	until := now
	c.Cuts = slices.Clone(c.Cuts)
	for i, x := range c.Cuts {
		switch size := x.To.Sub(x.From); {
		case x.Code != "clock_jumped":
		case x.Maybe:
			c.Cuts[i].Maybe = size < back
		case size <= 2*back && x.From.Before(until): // that jump was the mistake which is corrected now
			until = x.From
		}
	}
	for _, x := range slices.Backward(c.Cuts) {
		if !x.Maybe && until.After(x.From) && !until.After(x.To) {
			until = x.From
		}
	}
	if until.Before(c.CoveredAt) {
		if c.CoveredAt.After(c.SeenAt) {
			c.SeenAt = c.CoveredAt
		}
		c.CoveredAt, c.CoveredPos = until, 0
	}
}

func getConfig(ctx context.Context, st store.Ops, envID, resID string) (*Config, error) {
	r, err := st.GetRecord(ctx, KindConfig, confID(envID, resID))
	if err != nil {
		return nil, err
	}
	var c Config
	return &c, json.Unmarshal(r.Data, &c)
}

func putRecord(ctx context.Context, st store.Ops, kind, id, envID string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return st.PutRecord(ctx, &store.Record{Kind: kind, ID: id, Scope: "environment", ScopeID: envID, Data: raw})
}

func putConfig(ctx context.Context, st store.Ops, c *Config) error {
	return putRecord(ctx, st, KindConfig, c.id(), c.EnvironmentID, c)
}

func putChain(ctx context.Context, st store.Ops, c *Chain) error {
	return putRecord(ctx, st, KindChain, c.ID, c.EnvironmentID, c)
}

func getChain(ctx context.Context, st store.Ops, id string) (*Chain, error) {
	r, err := st.GetRecord(ctx, KindChain, id)
	if err != nil {
		return nil, err
	}
	var c Chain
	return &c, json.Unmarshal(r.Data, &c)
}

// listChains returns a resource's archives, oldest first. resID "": those of the whole environment.
func listChains(ctx context.Context, st store.Ops, envID, resID string) ([]*Chain, error) {
	var out []*Chain
	for after := ""; ; {
		page, err := st.ListRecords(ctx, store.RecordFilter{Kind: KindChain, Scope: "environment", ScopeIDs: []string{envID}}, store.Page{After: after, Limit: 500})
		if err != nil {
			return nil, err
		}
		for _, r := range page.Items {
			var c Chain
			if err := json.Unmarshal(r.Data, &c); err != nil {
				return nil, fmt.Errorf("archive record %s is damaged: %w", r.ID, err)
			}
			if resID == "" || c.ResourceID == resID {
				out = append(out, &c)
			}
		}
		if page.Next == "" {
			break
		}
		after = page.Next
	}
	slices.SortStableFunc(out, func(a, b *Chain) int { return a.StartedAt.Compare(b.StartedAt) })
	return out, nil
}

// listBases returns a resource's base backups in any state, oldest first. resID "": those of the whole environment.
func listBases(ctx context.Context, st store.Ops, envID, resID string) ([]*store.Backup, error) {
	var out []*store.Backup
	for after := ""; ; {
		page, err := st.ListBackups(ctx, store.BackupFilter{EnvironmentID: envID, ResourceID: resID}, store.Page{After: after, Limit: 500})
		if err != nil {
			return nil, err
		}
		for _, b := range page.Items {
			if b.Method == backup.MethodBase {
				out = append(out, b)
			}
		}
		if page.Next == "" {
			break
		}
		after = page.Next
	}
	slices.Reverse(out)
	return out, nil
}

// baseInfo is what a base backup's row says (Backup.Meta, written by Manager.Base).
type baseInfo struct {
	ID         string
	Chain      string
	Timeline   uint32
	Start, End LSN       // the log it needs to be consistent
	EndTime    time.Time // the database's clock right after it ended
	Bytes      int64
	Pinned     bool
	Backup     *store.Backup
}

func readBase(b *store.Backup) (baseInfo, bool) {
	if b.State != store.BackupSucceeded || b.Method != backup.MethodBase {
		return baseInfo{}, false
	}
	s, err1 := parseLSN(b.Meta["start_lsn"])
	e, err2 := parseLSN(b.Meta["end_lsn"])
	at, err3 := time.Parse(time.RFC3339Nano, b.Meta["end_time"])
	if errors.Join(err1, err2, err3) != nil {
		return baseInfo{}, false
	}
	tli, _ := strconv.ParseUint(b.Meta["timeline"], 10, 32)
	return baseInfo{ID: b.ID, Chain: b.Meta["chain"], Timeline: uint32(tli), Start: s, End: e, EndTime: at, Bytes: b.SizeBytes, Pinned: b.Pinned, Backup: b}, true
}

// basesOf are the usable base backups of c, oldest first: a base counts only
// once the archive passed its end, because Postgres refuses to start without
// the log written while it was taken. One from after a switch, taken on the old
// primary, has changes the database never had.
func basesOf(c *Chain, bases []*store.Backup) []baseInfo {
	var out []baseInfo
	for _, b := range bases {
		if i, ok := readBase(b); ok && i.Chain == c.ID && i.Start >= c.Start && i.End <= c.End && (i.Timeline == 0 || i.End <= c.limit(i.Timeline)) && !i.EndTime.After(c.CoveredAt) && !c.broken(i) {
			out = append(out, i)
		}
	}
	slices.SortFunc(out, func(a, b baseInfo) int { return a.EndTime.Compare(b.EndTime) })
	return out
}

// until is the newest moment c can restore.
func (c *Chain) until() time.Time {
	for _, x := range c.Cuts {
		if x.To.IsZero() {
			return x.From
		}
	}
	return c.CoveredAt
}

// broken: the base backup is gone, or a part of the log it needs itself.
func (c *Chain) broken(b baseInfo) bool {
	return slices.Contains(c.Gone, b.ID) || slices.ContainsFunc(c.Cuts, func(x Cut) bool { return x.breaks(b, c.SegmentSize) })
}

func (x Cut) breaks(b baseInfo, segment int64) bool {
	return x.End > b.Start.segStart(segment) && x.Start < b.End
}

const codeHole = "archive_hole"

// setHoles replaces the log that is known to be missing. What is known of the
// clock stays.
func (c *Chain) setHoles(holes []Cut) {
	c.Cuts = slices.DeleteFunc(slices.Clone(c.Cuts), func(x Cut) bool { return x.Code == codeHole })
	for _, x := range holes {
		c.addCut(x)
	}
}

// newChainID is short: it is also part of the slot's name.
func newChainID() string { return domain.NewID("pch") }

// slotName is kild_pitr_<the chain id's random part>: lower case letters, digits and _ only.
func slotName(chainID string) string { return slotPrefix + backup.SafeKey(backup.ShortID(chainID)) }

const slotPrefix = "kild_pitr_"
