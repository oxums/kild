//go:build !usercli

package main

import (
	"context"
	"errors"
	"time"

	"github.com/lu2000luk/kild/core/sso"
)

// The cut-off on the server's own host. A server that runs beside it notices at every request, and ends what is
// open as soon as it takes the job that this leaves (sso.JobCutOff).
func init() {
	cutOffHere = func(ctx context.Context, dataDir string, ask func(hostCut) error) (*hostCut, error) {
		h, err := openHere(ctx, dataDir, cutOffCommand)
		if err != nil {
			return nil, err
		}
		defer func() { _ = h.Close() }()
		problem := func(err error) error {
			if p, ok := errors.AsType[*sso.Problem](err); ok {
				return &cliError{What: p.Title, Why: p.Detail, Code: p.Code, err: err}
			}
			return h.problem(err)
		}
		name, would, err := sso.WouldCutOff(ctx, h.Store, time.Now())
		if err != nil {
			return nil, problem(err)
		}
		cut := &hostCut{Name: name, End: hostEnd(would), Database: h.name, InUse: h.inUse}
		if err := ask(*cut); err != nil {
			return nil, err
		}
		end, err := sso.CutOffMain(ctx, h.Store, nil, nil, time.Now())
		if err != nil {
			return nil, problem(err)
		}
		cut.State, cut.End = end.Why, hostEnd(*end)
		return cut, nil
	}
}

func hostEnd(e sso.MainEnd) *apiMainEnd {
	return &apiMainEnd{At: e.At, By: e.By, Sessions: e.Sessions, Made: e.Made, Accesses: e.Accesses, SignIns: e.SignIns, Accounts: e.Accounts}
}
