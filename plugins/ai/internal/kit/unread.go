package kit

import (
	"crypto/sha256"
	"slices"
	"sync"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

// Unread is the reasoning a provider refused to read again. Reasoning is bound
// to what it was made with: Claude's to the instructions, the tools and the
// messages before it, OpenAI's to the organization of the API key. Sent again
// after a change of those (a saved note, an update of Kild, a key of your own)
// it has every later message refused, so it is left out from then on.
// Reasoning made since then stays.
// shortcut: in memory, so after a restart the provider refuses it once more;
// keep it with the conversation if that request ever matters.
type Unread struct{ blocks sync.Map }

// Refused marks the blocks of msgs that are reasoning, and reports whether one
// was not marked before: then sending the request again can help.
func (u *Unread) Refused(msgs []*aiv1.Message, reasoning func(*aiv1.Block) bool) bool {
	found := false
	for _, m := range msgs {
		for _, b := range m.Content {
			if reasoning(b) {
				_, known := u.blocks.LoadOrStore(sha256.Sum256(b.Raw), true)
				found = found || !known
			}
		}
	}
	return found
}

// Without is msgs without the marked blocks.
func (u *Unread) Without(msgs []*aiv1.Message) []*aiv1.Message {
	out := make([]*aiv1.Message, len(msgs))
	for i, m := range msgs {
		out[i] = &aiv1.Message{Role: m.Role, Content: slices.DeleteFunc(slices.Clone(m.Content), func(b *aiv1.Block) bool {
			if len(b.Raw) == 0 {
				return false
			}
			_, marked := u.blocks.Load(sha256.Sum256(b.Raw))
			return marked
		})}
	}
	return out
}
