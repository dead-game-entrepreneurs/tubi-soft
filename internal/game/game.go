// Package game holds what every title shares regardless of the services it
// composes: its identity (Info) and small GS value helpers. Behavior lives in
// internal/service/<name>; titles compose services in internal/games/<slug>.
package game

import (
	"errors"
	"fmt"
)

// ErrUnsupported marks an operation whose wire format a title has not
// implemented or verified (UnsupportedOperation in the Python service).
var ErrUnsupported = errors.New("unsupported operation")

// Unsupported returns an ErrUnsupported error naming the title and operation.
func Unsupported(slug, what string) error {
	return fmt.Errorf("%s %s: %w", slug, what, ErrUnsupported)
}

// Info is a title's identity: what configuration, GSConnect and logs need to
// know before any service is built.
type Info struct {
	Slug, Product, DisplayName, GameVersion, SDKVersion string
	// Name and Platform are the title as the README lists it, for the public stats document
	// (docs/stats-api.md); DisplayName is what the game is sent on the wire.
	Name, Platform string
	// Router TCP/host UDP, launcher TCP and NAT UDP (docs/ports.md).
	DefaultPorts [3]int
	// RelayPool is the default first and last UDP port of a peer-hosted
	// title's relay pool (docs/ports.md); zero for dedicated-server titles.
	RelayPool [2]int
	// INI section header for the bootstrap response; "" for none.
	BootstrapSection string
	// Bootstrap keys in order: router IP, router port, launcher port, NAT IP,
	// NAT port, then chat IP and chat port when ChatPort is set. Nil uses
	// DefaultBootstrapKeys.
	BootstrapKeys []string
	// Default chat (IRC) port; 0 for titles without a chat server.
	ChatPort int
	// The two login notices; TUBISOFT_<SLUG>_NEWS_1/_2 replace them.
	News [2]string
}

var DefaultBootstrapKeys = []string{"routerip0", "routerport0", "routerlauncherport0", "natserverip0", "natserverport0"}
