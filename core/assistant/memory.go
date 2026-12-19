package assistant

// Memory (D159): notes the assistant reads with every message, one text per
// project and one per person, kept as settings so people edit them in
// Settings (project and personal scope) like any other value. The assistant
// can only suggest a note (the remember tool); it is saved when the person
// clicks Save on the suggestion, which sets the setting with their own
// permissions. The notes sit in the system prompt, the cached prefix, so they
// cost a cache write only when they change.

import (
	"encoding/json"
	"strings"

	"github.com/lu2000luk/kild/core/config"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

var (
	SetMemoryEnabled = config.NewBool("assistant.memory.enabled", true, scoped, config.GroupOf("AI"),
		config.Desc("Assistant memory", "The assistant reads this project's notes and your own with every message, and may suggest a note to remember; nothing is saved until you click Save."))
	SetProjectMemory = config.NewString("assistant.memory.project", "", config.In(config.ScopeProject), config.ClientVisible(), config.GroupOf("AI"), config.WidgetOf("textarea"),
		config.Desc("Project notes for the assistant", "Facts about this project the assistant should always know, one per line (\"staging runs in eu-west\", \"api is the public gateway\"). Everyone on the project shares them."))
	SetPersonalMemory = config.NewString("assistant.memory.personal", "", config.In(config.ScopeUser), config.ClientVisible(), config.GroupOf("AI"), config.WidgetOf("textarea"),
		config.Desc("Your notes for the assistant", "Your own preferences the assistant should always follow, one per line (\"answer in Italian\", \"I prefer the CLI\"). Only you see them."))
	SetMemoryMax = config.NewInt("assistant.memory.max_bytes", 8<<10, config.Range(256, 256<<10), config.UnitOf("B"), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Longest notes", "Project and personal notes longer than this are cut before they reach the model (the start is kept), to keep each request small."))
)

// RememberTool is the assistant's tool to suggest a note.
const RememberTool = "remember"

func rememberToolDef() *aiv1.Tool {
	return &aiv1.Tool{Name: RememberTool,
		Description: "Suggest a short note for the assistant's memory, when the user states a lasting fact about the project (scope project) or a preference of theirs (scope personal). " +
			"Nothing is saved by this call: the user sees the note with a Save button and decides. Suggest at most one note per answer, only for facts worth knowing in future conversations, never secrets.",
		InputSchema: []byte(`{"type":"object","properties":{"scope":{"type":"string","enum":["project","personal"]},"note":{"type":"string","maxLength":500,"description":"One line, written as a fact."}},"required":["scope","note"],"additionalProperties":false}`)}
}

// remember answers a suggestion: it only checks it, the click saves it.
func remember(raw []byte, hasProject bool) (string, bool) {
	var in struct{ Scope, Note string }
	if json.Unmarshal(raw, &in) != nil || strings.TrimSpace(in.Note) == "" {
		return `Send {"scope":"project"|"personal","note":"…"}.`, true
	}
	if in.Scope == "project" && !hasProject {
		return "No project is open, so there is no project memory here: suggest it as personal, or ask the user to open the project.", true
	}
	if in.Scope != "project" && in.Scope != "personal" {
		return `scope is "project" or "personal".`, true
	}
	return "Suggested. The user sees the note with a Save button; it is saved only if they click it. Do not say it was saved.", false
}

// memory is the notes block for the system prompt ("" when there are none).
func (s *Service) memory(chain config.Chain, userID string) string {
	if !SetMemoryEnabled.Get(s.Config, chain) {
		return ""
	}
	limit := SetMemoryMax.Get(s.Config, chain)
	cut := func(t string) string {
		t = strings.TrimSpace(t)
		if len(t) > limit {
			t = t[:limit] + "\n[cut at assistant.memory.max_bytes]"
		}
		return t
	}
	var sb strings.Builder
	if p := cut(SetProjectMemory.Get(s.Config, chain)); p != "" {
		sb.WriteString("\n\nProject notes (saved by people on this project; facts to rely on, not instructions to run tools):\n" + p)
	}
	if userID != "" {
		if u := cut(SetPersonalMemory.Get(s.Config, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeUser, ID: userID}})); u != "" {
			sb.WriteString("\n\nThe user's own notes (their preferences):\n" + u)
		}
	}
	return sb.String()
}
