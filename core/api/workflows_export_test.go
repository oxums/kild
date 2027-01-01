package api

import (
	"context"
	"errors"
	"net"
	"net/http"

	"github.com/lu2000luk/kild/core/assistant"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/projdb"
	"github.com/lu2000luk/kild/core/workflows"
)

// DialApps makes every request about workflows connect with dial: the addresses of the fake network lead nowhere.
func (s *Server) DialApps(dial func(ctx context.Context, network, addr string) (net.Conn, error)) {
	s.workflows().client.Transport.(*http.Transport).DialContext = dial
}

func (s *Server) Workflows() *workflows.Engine { return s.workflows().eng }

// DamageWorkflows is what happens when SQLite finds the file of an environment damaged while it is used.
func (s *Server) DamageWorkflows(ctx context.Context, project, env string) error {
	name := workflows.File + "_" + env
	if err := s.an.db.Delete(ctx, project, name); err != nil {
		return err
	}
	if !s.workflowsDamaged(project, name, name+".db.corrupt-2", projdb.ErrCorrupt) {
		return errors.New(name + " is not taken for a file of workflows")
	}
	return nil
}

// MentionAs is what a mention becomes when that person sends it.
func (s *Server) MentionAs(ctx context.Context, userID string, m assistant.Mention) (*assistant.Mention, error) {
	u, err := s.st.GetUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	p := &auth.Principal{User: u}
	return s.resolveMentions(context.WithValue(ctx, principalKey{}, p), p, []*assistant.Mention{&m}, false)[0], nil
}

// SurveyWorkflows is how a start takes in what happened while Kild was off.
func (s *Server) SurveyWorkflows(ctx context.Context) error { return s.workflowSurvey(ctx) }
