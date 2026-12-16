// Package estimate counts tokens roughly for providers without a counting
// endpoint: about four characters a token, the usual rule of thumb.
package estimate

import aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"

// Tokens estimates the input tokens of a request.
func Tokens(system string, msgs []*aiv1.Message, tools []*aiv1.Tool) uint64 {
	n := len(system)
	for _, m := range msgs {
		for _, b := range m.Content {
			n += len(b.Text) + len(b.Input) + len(b.Raw)
		}
	}
	for _, t := range tools {
		n += len(t.Name) + len(t.Description) + len(t.InputSchema)
	}
	return uint64(n/4 + 1) //nolint:gosec // non-negative
}
