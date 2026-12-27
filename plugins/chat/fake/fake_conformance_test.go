package fake_test

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/plugins/chat/fake"
	"github.com/lu2000luk/kild/test/conformance"
)

func init() {
	conformance.RegisterChatSigner("fake", func(_ json.RawMessage, kind, id, text string, now time.Time) (map[string]string, []byte) {
		q := fake.Request{Type: kind, ID: id, User: fake.Who{ID: "u1", Name: "ada"}, Team: fake.Who{ID: "t1", Name: "Fake Team"}, Channel: fake.Who{ID: "ops", Name: "ops"}}
		if kind == "button" {
			q.Action, q.Message = text, "m1"
		} else if verb, typed, _ := strings.Cut(text, " "); kind == "suggest" {
			q.Text, q.Focus, q.Fields = verb, "service", map[string]string{"service": typed}
		} else {
			q.Text = text
		}
		body, _ := json.Marshal(q)
		ts := now.Unix()
		return map[string]string{"x-fake-timestamp": strconv.FormatInt(ts, 10), "x-fake-signature": fake.Sign("", ts, body)}, body
	})
}

func TestConformance(t *testing.T) {
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "chat", Definition: component.Definition{ID: fake.ID, Mode: component.ModeInProc, Factory: fake.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
