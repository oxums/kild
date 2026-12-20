package kvs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"connectrpc.com/connect"

	kvv1 "github.com/lu2000luk/kild/gen/kild/kv/v1"
	"github.com/lu2000luk/kild/plugins/kv/builtin"
)

// Line is one key of an export or import (NDJSON, one per line).
type Line struct {
	Ns          *string         `json:"ns,omitempty"`
	Key         string          `json:"key"`
	ContentType string          `json:"contentType,omitempty"`
	ExpiresAt   int64           `json:"expiresAt,omitempty"` // unix ms
	Value       json.RawMessage `json:"value,omitempty"`
	Text        *string         `json:"text,omitempty"`
	Data        *string         `json:"data,omitempty"`
}

// Export writes a store's keys as NDJSON: one namespace, or all of them when
// ns is nil. Built-in stores read one consistent snapshot.
func (s *Service) Export(ctx context.Context, k *KV, ns *string, w io.Writer) (int, error) {
	m := &kvv1.ExportRequest{Store: k.StoreName(), AllNamespaces: ns == nil}
	if ns != nil {
		m.Ns = *ns
	}
	enc := json.NewEncoder(w)
	n := 0
	err := k.Backend.Export(ctx, m, func(page *kvv1.ExportResponse) error {
		for _, e := range page.Entries {
			nsv := e.Ns
			l := Line{Ns: &nsv, Key: e.Key, ContentType: e.ContentType, ExpiresAt: e.ExpiresAtMs}
			l.Value, l.Text, l.Data = Encode(e.ContentType, e.Value)
			if err := enc.Encode(l); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	return n, err
}

// Skipped is an import line that was not written, and why.
type Skipped struct {
	Line   int    `json:"line"`
	Reason string `json:"reason"`
}

// maxSkipped is how many skipped lines an import reports.
const maxSkipped = 100

// Import reads NDJSON lines (as Export writes them) and puts each key
// unconditionally, in batches of kv.bulk.max, so running it again gives the
// same data. A line's own ns wins over ns. Lines that cannot be written
// (bad JSON, a bad key, too large, already expired) are skipped and named.
func (s *Service) Import(ctx context.Context, k *KV, ns string, r io.Reader) (count int, skipped []Skipped, err error) {
	skipped = []Skipped{}
	batch := SetBulkMax.Get(s.cfg, k.Chain())
	ops := make([]*kvv1.Op, 0, batch)
	flush := func() error {
		if len(ops) == 0 {
			return nil
		}
		_, err := Call(ctx, s, k, func() (*connect.Response[kvv1.BulkResponse], error) {
			return k.Backend.Bulk(ctx, connect.NewRequest(&kvv1.BulkRequest{Store: k.StoreName(), Ops: ops}))
		})
		if err != nil {
			return err
		}
		count += len(ops)
		ops = ops[:0]
		return nil
	}
	skip := func(line int, why string) {
		if len(skipped) < maxSkipped {
			skipped = append(skipped, Skipped{Line: line, Reason: why})
		}
	}
	br := bufio.NewReaderSize(r, 64<<10)
	now := s.now().UnixMilli()
	for line := 1; ; line++ {
		b, rerr := br.ReadBytes('\n')
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return count, skipped, rerr
		}
		if b = bytes.TrimSpace(b); len(b) > 0 {
			if why := s.importLine(k, ns, b, now, &ops); why != "" {
				skip(line, why)
			}
			if len(ops) >= batch {
				if err := flush(); err != nil {
					return count, skipped, fmt.Errorf("line %d: %w", line, err)
				}
			}
		}
		if rerr != nil {
			break
		}
	}
	if err := flush(); err != nil {
		return count, skipped, err
	}
	return count, skipped, nil
}

// importLine checks one line and adds its put; the answer is why it was skipped.
func (s *Service) importLine(k *KV, ns string, b []byte, now int64, ops *[]*kvv1.Op) string {
	var l Line
	if err := json.Unmarshal(b, &l); err != nil {
		return "not a JSON object: " + err.Error()
	}
	if l.Ns != nil {
		ns = *l.Ns
	}
	if why := builtin.ValidNamespace(ns); why != "" {
		return why
	}
	if why := builtin.ValidKey(l.Key, int(k.Settings.KeyMaxBytes)); why != "" {
		return why
	}
	if l.ExpiresAt != 0 && l.ExpiresAt <= now {
		return "it expired already"
	}
	v, ct, err := Decode(l.Value, l.Text, l.Data, l.ContentType)
	if err != nil {
		return err.Error()
	}
	if uint64(len(v)) > k.Settings.ValueMaxBytes {
		return fmt.Sprintf("the value is %d bytes, over this store's limit of %d", len(v), k.Settings.ValueMaxBytes)
	}
	*ops = append(*ops, &kvv1.Op{Op: &kvv1.Op_Put{Put: &kvv1.PutRequest{Ns: ns, Key: l.Key, Value: v, ContentType: ct, ExpiresAtMs: max(l.ExpiresAt, 0)}}})
	return ""
}
