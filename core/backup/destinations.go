package backup

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
)

func destAD(id, field string) string { return "backup_destination." + id + "." + field }

// SealConfig seals the kind's secret fields of cfg (plaintext values) for
// destination id. Fields left out of cfg keep prev's sealed value, so an edit
// that does not resend a secret keeps it.
func (s *Service) SealConfig(ctx context.Context, kind, id string, cfg, prev json.RawMessage) (json.RawMessage, error) {
	m := map[string]any{}
	if len(cfg) > 0 {
		if err := json.Unmarshal(cfg, &m); err != nil {
			return nil, fmt.Errorf("%w: config is not a JSON object: %v", store.ErrInvalid, err)
		}
	}
	old := map[string]any{}
	_ = json.Unmarshal(prev, &old) // no previous config: nothing to keep
	for _, f := range SecretFields[kind] {
		v, ok := m[f].(string)
		switch {
		case !ok || v == "set": // not resent (views show "set"): keep the stored one
			if o, ok := old[f]; ok {
				m[f] = o
			} else {
				delete(m, f)
			}
		case v == "" || v == "unset":
			delete(m, f)
		case !secrets.IsSealed(v):
			sealed, err := s.st.Sealer().Seal(ctx, s.st, secrets.Instance, destAD(id, f), []byte(v))
			if err != nil {
				return nil, err
			}
			m[f] = sealed
		}
	}
	return json.Marshal(m)
}

// openConfig returns a destination's config with secret fields opened.
func (s *Service) openConfig(ctx context.Context, d *store.BackupDestination) (json.RawMessage, error) {
	m := map[string]any{}
	if err := json.Unmarshal(d.Config, &m); err != nil {
		return nil, err
	}
	for _, f := range SecretFields[d.Kind] {
		if v, ok := m[f].(string); ok && secrets.IsSealed(v) {
			pt, err := s.st.Sealer().Open(ctx, s.st, destAD(d.ID, f), v)
			if err != nil {
				return nil, problemf("destination_secret", "The destination's "+f+" cannot be decrypted",
					"It was sealed with a key this server does not have (a restored database with another master key?).",
					"Enter it again: kild backup destinations add … or edit the destination in Settings → Backups.", err)
			}
			m[f] = string(pt)
		}
	}
	return json.Marshal(m)
}

// RedactConfig is a destination's config for views: secret fields are "set" or "unset".
func RedactConfig(d *store.BackupDestination) json.RawMessage {
	m := map[string]any{}
	_ = json.Unmarshal(d.Config, &m) // malformed config shows as empty
	for _, f := range SecretFields[d.Kind] {
		if v, ok := m[f].(string); ok && v != "" {
			m[f] = "set"
		} else {
			m[f] = "unset"
		}
	}
	raw, _ := json.Marshal(m)
	return raw
}

// OpenDestination opens a stored destination by id ("" = the default one).
func (s *Service) OpenDestination(ctx context.Context, id string) (Destination, *store.BackupDestination, error) {
	var d *store.BackupDestination
	var err error
	if id == "" {
		d, err = s.DefaultDestination(ctx)
	} else {
		d, err = s.st.GetBackupDestination(ctx, id)
	}
	if err != nil {
		return nil, nil, err
	}
	dst, err := s.openStored(ctx, d)
	return dst, d, err
}

func (s *Service) openStored(ctx context.Context, d *store.BackupDestination) (Destination, error) {
	cfg, err := s.openConfig(ctx, d)
	if err != nil {
		return nil, err
	}
	return Open(ctx, d.Kind, s.openEnv(), cfg)
}

// DefaultDestination is the destination marked default, else the only or
// first one, else a new local destination ("Local disk", <data dir>/backups)
// created on first use so backups work out of the box.
func (s *Service) DefaultDestination(ctx context.Context) (*store.BackupDestination, error) {
	ds, err := s.st.ListBackupDestinations(ctx)
	if err != nil {
		return nil, err
	}
	for _, d := range ds {
		if d.IsDefault {
			return d, nil
		}
	}
	if len(ds) > 0 {
		return ds[0], nil
	}
	d := &store.BackupDestination{ID: domain.NewID("bdst"), Name: "Local disk", Kind: KindLocal, Config: json.RawMessage(`{}`), IsDefault: true}
	if err := s.st.CreateBackupDestination(ctx, d); err != nil {
		if errors.Is(err, store.ErrConflict) { // created concurrently
			return s.DefaultDestination(ctx)
		}
		return nil, err
	}
	return d, nil
}

// Check is one step of a destination test.
type Check struct {
	Name       string             `json:"name"`
	OK         bool               `json:"ok"`
	DurationMs int64              `json:"durationMs"`
	Error      *store.BackupError `json:"error"`
}

// TestResult is the outcome of Test destination.
type TestResult struct {
	OK     bool    `json:"ok"`
	Checks []Check `json:"checks"`
}

// TestDestination writes, stats, reads back, lists and deletes a probe object
// and reports each step with what/why/fix. Free space is reported when the
// destination knows it.
func (s *Service) TestDestination(ctx context.Context, d *store.BackupDestination) TestResult {
	res := TestResult{OK: true}
	timeout := setTestTimeout.Get(s.cfg, config.Instance)
	step := func(name string, f func(ctx context.Context) error) bool {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		start := time.Now()
		err := f(ctx)
		c := Check{Name: name, OK: err == nil, DurationMs: time.Since(start).Milliseconds()}
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				err = problemf("timeout", name+" timed out", fmt.Sprintf("No answer within %s.", timeout),
					"Check the endpoint is reachable from the Kild server (firewall, proxy), or raise backup.destination.test_timeout.", err)
			}
			c.Error = errOf(err, "destination_error", name+" failed")
			res.OK = false
		}
		res.Checks = append(res.Checks, c)
		return err == nil
	}
	var dst Destination
	if !step("Open", func(ctx context.Context) error {
		var err error
		dst, err = s.openStored(ctx, d)
		return err
	}) {
		return res
	}
	probe := make([]byte, 64<<10)
	_, _ = rand.Read(probe)
	key := probeDir + "/" + domain.NewID("probe") + ".bin"
	if !step("Write", func(ctx context.Context) error { return dst.Put(ctx, key, bytes.NewReader(probe), int64(len(probe))) }) {
		return res
	}
	defer func() { _ = dst.Delete(context.WithoutCancel(ctx), key) }() // the probe never stays behind
	step("Stat", func(ctx context.Context) error {
		info, err := dst.Stat(ctx, key)
		if err == nil && info.Size != int64(len(probe)) {
			err = problemf("size_mismatch", "The stored probe has the wrong size", fmt.Sprintf("Wrote %d bytes, the destination reports %d.", len(probe), info.Size),
				"A proxy or gateway in front of the store is altering uploads; check it.", nil)
		}
		return err
	})
	step("Read", func(ctx context.Context) error {
		r, err := dst.Get(ctx, key, 1024, 4096)
		if err != nil {
			return err
		}
		defer func() { _ = r.Close() }()
		got, err := io.ReadAll(r)
		if err == nil && !bytes.Equal(got, probe[1024:1024+4096]) {
			err = problemf("read_mismatch", "The probe read back differs from what was written", "A ranged read returned other bytes.",
				"The store or a proxy does not honour Range requests correctly; check its compatibility.", nil)
		}
		return err
	})
	step("List", func(ctx context.Context) error {
		objs, err := dst.List(ctx, probeDir+"/")
		if err != nil {
			return err
		}
		for _, o := range objs {
			if o.Key == key {
				return nil
			}
		}
		return problemf("list_missing", "The probe is not listed", "Listing the probe's prefix did not return it.", "Check the destination's prefix setting and that the key may list the bucket.", nil)
	})
	step("Delete", func(ctx context.Context) error { return dst.Delete(ctx, key) })
	step("Free space", func(ctx context.Context) error {
		free, err := dst.Free(ctx)
		if err != nil || free < 0 {
			return err
		}
		if free < 1<<30 {
			return problemf("low_space", "Less than 1 GiB free at the destination", fmt.Sprintf("Only %d MiB are free.", free>>20),
				"Free space or point the destination at a bigger disk before backups fill it.", nil)
		}
		return nil
	})
	return res
}

// probeDir is where testing a destination writes.
const probeDir = ".kild-probe"

// validateName checks a destination name.
func validateName(name string) error {
	if n := strings.TrimSpace(name); n == "" || len(n) > 100 {
		return fmt.Errorf("%w: a destination needs a name of 1–100 characters", store.ErrInvalid)
	}
	return nil
}

// DestinationInput creates or changes a destination. Nil fields keep their value on update.
type DestinationInput struct {
	Name      *string
	Kind      string // create only
	Config    json.RawMessage
	IsDefault *bool
}

// SaveDestination creates (id "") or updates a destination: secrets are
// sealed and the config is checked by opening it (no network call; use
// TestDestination for that).
func (s *Service) SaveDestination(ctx context.Context, id string, in DestinationInput) (*store.BackupDestination, error) {
	d := &store.BackupDestination{}
	if id != "" {
		cur, err := s.st.GetBackupDestination(ctx, id)
		if err != nil {
			return nil, err
		}
		d = cur
	} else {
		if !slices.Contains(Kinds(), in.Kind) {
			return nil, fmt.Errorf("%w: unknown destination kind %q; use one of %s", store.ErrInvalid, in.Kind, strings.Join(Kinds(), ", "))
		}
		d.ID, d.Kind, d.Config = domain.NewID("bdst"), in.Kind, json.RawMessage(`{}`)
	}
	if in.Name != nil {
		d.Name = strings.TrimSpace(*in.Name)
	}
	if err := validateName(d.Name); err != nil {
		return nil, err
	}
	if in.IsDefault != nil {
		d.IsDefault = *in.IsDefault
	}
	if in.Config != nil {
		cfg, err := s.SealConfig(ctx, d.Kind, d.ID, in.Config, d.Config)
		if err != nil {
			return nil, err
		}
		d.Config = cfg
	}
	probe := *d
	if _, err := s.openStored(ctx, &probe); err != nil {
		var p *Problem
		if errors.As(err, &p) {
			return nil, p
		}
		return nil, fmt.Errorf("%w: %v", store.ErrInvalid, err)
	}
	if id == "" {
		err := s.st.CreateBackupDestination(ctx, d)
		if errors.Is(err, store.ErrConflict) {
			return nil, fmt.Errorf("%w: a destination named %q exists; pick another name", store.ErrConflict, d.Name)
		}
		return d, err
	}
	return d, s.st.UpdateBackupDestination(ctx, d)
}
