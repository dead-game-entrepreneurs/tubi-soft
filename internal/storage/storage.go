// Package storage holds persistent data: the shared account directory, social
// lists, the router key and title ladders. PostgreSQL is the production store;
// Memory serves tests and quick local runs.
//
// Title ladders add their own interfaces in separate files of this package
// (for example R6Ladders), implemented by both *Postgres and *Memory. Title
// adapters type-assert the Store they receive to the interface they need.
package storage

import (
	"context"
	"errors"
)

var ErrNotFound = errors.New("storage: not found")

// Fold returns the case-folded account key, matching Python's str.casefold()
// (CPython 3.13, Unicode 15.1, as deployed) for the stored name_key column.
func Fold(name string) string { return fold(name) }

// Friend is one friends-list entry.
type Friend struct{ Name, Group string }

// Accounts is the account directory shared by every title. Names are matched
// case-insensitively through Fold; results return display spellings.
type Accounts interface {
	// CreateAccount returns false if the case-folded name already exists.
	CreateAccount(ctx context.Context, username, password string) (bool, error)
	// VerifyAccount checks a password and records the login time on success.
	VerifyAccount(ctx context.Context, username, password string) (bool, error)
	FindAccount(ctx context.Context, username string) (name string, ok bool, err error)
	SearchAccounts(ctx context.Context, text string, limit int) ([]string, error)

	Friends(ctx context.Context, owner string) ([]Friend, error)
	AddFriend(ctx context.Context, owner, friend, group string) (name string, ok bool, err error)
	RemoveFriend(ctx context.Context, owner, friend string) (bool, error)

	Ignored(ctx context.Context, owner string) ([]string, error)
	AddIgnored(ctx context.Context, owner, name string) (display string, ok bool, err error)
	RemoveIgnored(ctx context.Context, owner, name string) (bool, error)
	// Ignoring returns the case-folded names among names that owner ignores.
	Ignoring(ctx context.Context, owner string, names []string) (map[string]bool, error)

	SetCountry(ctx context.Context, owner, code string) (bool, error)
	Country(ctx context.Context, name string) (string, error)

	// RouterKey returns the stored legacy router key (PEM), creating it with
	// generate on first use. Concurrent first calls store exactly one key.
	RouterKey(ctx context.Context, generate func() ([]byte, error)) ([]byte, error)
}

// Store is what title factories receive.
type Store interface {
	Accounts
}
