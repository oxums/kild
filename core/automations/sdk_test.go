package automations

import (
	"testing"

	"github.com/lu2000luk/kild/core/issues"
	"github.com/lu2000luk/kild/core/webhooks"
)

// TestErrorsOfStrangersStartNothing: whoever has the key of a page can send errors, and each start costs money.
func TestErrorsOfStrangersStartNothing(t *testing.T) {
	sent := &webhooks.Mapped{Type: issues.EventNew, Fields: map[string]string{issues.FieldFrom: issues.FromSDK}}
	r := &record{}
	r.Triggers = []AutomationTrigger{{Type: TriggerEvent, Events: []string{"issue.*"}}}
	if r.matches(sent) != nil || r.matches(&webhooks.Mapped{Type: issues.EventNew}) == nil {
		t.Fatal("only errors of the logs start it")
	}
	if r.Triggers[0].SDKErrors = true; r.matches(sent) == nil {
		t.Fatal("somebody asked for them")
	}
}
