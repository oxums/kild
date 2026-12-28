package api

import (
	"net/http"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

// LastingOps are the operations that ask a session of the main instance for the password first.
func LastingOps() map[string]bool { return lastingOps }

// AssistantMay says whether the assistant runs the operation by itself or with a click.
func (s *Server) AssistantMay(id string) bool { return assistantMay(s.opTools()[id], id) }

// AssistantRuns is one call of a tool by the assistant, for whoever sends r.
func (s *Server) AssistantRuns(r *http.Request, op, args string) string {
	p, err := s.Auth.Authenticate(r)
	if err != nil {
		return err.Error()
	}
	res, _ := (&assistantTools{s: s, p: p, ids: []string{op}}).Call(r.Context(), "asc_test", &aiv1.Block{Name: op, Input: []byte(args)})
	return res
}
