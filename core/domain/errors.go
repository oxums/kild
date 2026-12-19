package domain

import "errors"

// store.ErrNotFound and store.ErrInvalid are these same values. They live here so
// packages the slim CLI links (core/vars, core/iac) can return them without
// importing core/store (D175).
var (
	// ErrNotFound: the row does not exist (or was deleted).
	ErrNotFound = errors.New("not found")
	// ErrInvalid: the input breaks a domain rule. Wrapped with detail.
	ErrInvalid = errors.New("invalid")
)
