//go:build !usercli

package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/peerauth"
	"github.com/lu2000luk/kild/core/store"
)

func init() {
	resetHere = func(ctx context.Context, dataDir string, ask func(hostPassword, func(string) error) (string, error)) (*hostPassword, error) {
		h, err := openHere(ctx, dataDir, resetCommand)
		if err != nil {
			return nil, err
		}
		defer func() { _ = h.Close() }()
		owner, err := ownerOf(ctx, h.Store)
		if err != nil {
			return nil, h.problem(err)
		}
		if owner == nil {
			return nil, &cliError{What: "This Kild has no owner yet", Why: "Nobody has opened its setup link, so there is no password to set.", Fix: "Open the link in this file:", Cmd: "sudo cat " + quoteArg(filepath.Join(dataDir, SetupLinkFile)), Code: "setup_pending"}
		}
		file, err := loadFile(filepath.Join(dataDir, "instance.yaml"))
		if err != nil {
			return nil, h.problem(err)
		}
		cfg := config.NewResolver(h.ConfigStore(), file) // the rules for passwords are settings
		a := auth.New(auth.Options{Store: h.Store, Config: cfg})
		a.SignedOut = peerauth.New(peerauth.Options{Store: h.Store, Config: cfg}).Gone // where they are signed in with this account
		done := &hostPassword{Email: owner.Email, Database: h.name, InUse: h.inUse}
		pw, err := ask(*done, func(s string) error { return a.CheckPassword(s, owner.Name, owner.Email) })
		if err != nil {
			return nil, err
		}
		if done.Ended, err = a.ResetPassword(ctx, owner, pw); errors.Is(err, auth.ErrWeakPassword) {
			return nil, &cliError{What: "Choose another password", Why: upperFirst(strings.TrimPrefix(err.Error(), auth.ErrWeakPassword.Error()+": ")) + ".", Code: "weak_password", err: err}
		} else if err != nil {
			return nil, h.problem(err)
		}
		return done, nil
	}
}

func ownerOf(ctx context.Context, st store.Store) (*domain.User, error) {
	for p := (store.Page{Limit: 500}); ; {
		l, err := st.ListUsers(ctx, p)
		if err != nil {
			return nil, err
		}
		for _, u := range l.Items {
			if u.Role == domain.InstanceOwner {
				return u, nil
			}
		}
		if l.Next == "" {
			return nil, nil
		}
		p.After = l.Next
	}
}
