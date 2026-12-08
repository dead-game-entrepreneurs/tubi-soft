// Package proxy holds the shared GS proxy directory, short-lived proxy
// handoffs and query envelopes (the Python service's proxy.py).
//
// Title-specific service names and result schemas belong to title adapters.
// No credentials, peer addresses, tickets or query contents are persisted.
package proxy

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

var errInteger = errors.New("invalid proxy integer")

// Unsigned parses a decimal proxy integer of at most ten ASCII digits that is
// below 1<<bits.
func Unsigned(value string, bits int) (uint64, error) {
	if value == "" || len(value) > 10 {
		return 0, errInteger
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return 0, errInteger
		}
	}
	n, err := strconv.ParseUint(value, 10, 64)
	if err != nil || bits < 64 && n >= 1<<bits {
		return 0, errInteger
	}
	return n, nil
}

// UnsignedValue is Unsigned for a GS item, rejecting non-string items.
func UnsignedValue(value gs.Value, bits int) (uint64, error) {
	if !value.IsString() {
		return 0, errInteger
	}
	return Unsigned(value.Text, bits)
}

// Directory answers service lookup and selection on one authenticated router
// connection. It is used only by that connection's handler.
type Directory struct {
	profile    game.Profile
	address    string
	port       int
	advertised bool
}

func NewDirectory(profile game.Profile, address string, port int) *Directory {
	return &Directory{profile: profile, address: address, port: port}
}

var (
	errDirectoryRequest   = errors.New("invalid proxy directory request")
	errDirectoryService   = errors.New("unsupported proxy service")
	errDirectoryOperation = errors.New("unsupported proxy directory operation")
)

// Reply answers a directory request. A nil reply with a nil error means no
// reply (the client's socket-result notification).
func (d *Directory) Reply(fields []gs.Value) ([]gs.Value, error) {
	// 0x004ecf10 reports the socket result as ONE nested list, unlike
	// lookup/selection's operation-plus-list request envelope.
	if len(fields) == 1 && fields[0].IsList() && len(fields[0].Items) == 2 {
		items := fields[0].Items
		if (items[0].Is("3") || items[0].Is("4")) && items[1].Is("1") && d.advertised {
			return nil, nil
		}
	}
	if len(fields) != 2 || !fields[1].IsList() {
		return nil, errDirectoryRequest
	}
	operation, err := UnsignedValue(fields[0], 16)
	if err != nil {
		return nil, err
	}
	values := fields[1].Items
	switch {
	case operation == 1:
		if len(values) != 3 || !values[0].IsString() ||
			!slices.Contains(d.profile.Info().ProxyServices, values[0].Text) ||
			!values[1].Is("0") || !values[2].Is("0") {
			return nil, errDirectoryService
		}
		// 0x004eb1f0 reads service/version/instance, then server records.
		d.advertised = true
		server := gs.L(gs.S("1"), gs.S(d.address), gs.S(strconv.Itoa(d.port)))
		return []gs.Value{gs.S("38"), gs.L(gs.S("1"),
			gs.L(gs.S(values[0].Text), gs.S("0"), gs.S("0"), gs.L(server)))}, nil
	case operation == 2 && len(values) == 1 && values[0].Is("1") && d.advertised:
		// 0x004ec280 starts the proxy socket after this selection.
		return []gs.Value{gs.S("38"), gs.L(gs.S("2"), gs.L(gs.S("1")))}, nil
	}
	return nil, errDirectoryOperation
}

const (
	DefaultHandoffLimit    = 4096
	DefaultHandoffLifetime = 120 * time.Second
)

var ErrCapacity = errors.New("proxy handoff capacity reached")

type grant struct {
	peer, username string
	expires        time.Time
}

type loginKey struct{ peer, user, version string }

// Handoffs are one title's bounded, single-use proxy tickets and login
// authorizations; they never infer an IP's user. Handoffs has no lock of its
// own: the router uses it with the game runtime's state lock held.
type Handoffs struct {
	Limit    int
	Lifetime time.Duration
	// Now is the clock (time.Now by default).
	Now    func() time.Time
	grants map[string]grant
	logins map[loginKey]time.Time
}

func NewHandoffs() *Handoffs {
	return &Handoffs{
		Limit: DefaultHandoffLimit, Lifetime: DefaultHandoffLifetime, Now: time.Now,
		grants: map[string]grant{}, logins: map[loginKey]time.Time{},
	}
}

func (h *Handoffs) prune() time.Time {
	now := h.Now()
	for ticket, g := range h.grants {
		if !g.expires.After(now) {
			delete(h.grants, ticket)
		}
	}
	for key, expires := range h.logins {
		if !expires.After(now) {
			delete(h.logins, key)
		}
	}
	return now
}

// AuthorizeLogin allows one proxy login for an account at peer with an SDK
// version. Call it only after service selection on the authenticated wait
// connection.
func (h *Handoffs) AuthorizeLogin(peer, username, version string) error {
	now := h.prune()
	key := loginKey{peer, storage.Fold(username), version}
	if _, ok := h.logins[key]; !ok && len(h.grants)+len(h.logins) >= h.Limit {
		return errors.New("proxy authorization capacity reached")
	}
	h.logins[key] = now.Add(h.Lifetime)
	return nil
}

// ConsumeLogin redeems an authorization made by AuthorizeLogin.
func (h *Handoffs) ConsumeLogin(peer, username, version string) bool {
	h.prune()
	key := loginKey{peer, storage.Fold(username), version}
	if _, ok := h.logins[key]; !ok {
		return false
	}
	delete(h.logins, key)
	return true
}

// Issue creates a redirect ticket for username at peer.
func (h *Handoffs) Issue(peer, username string) (string, error) {
	now := h.prune()
	if len(h.grants)+len(h.logins) >= h.Limit {
		return "", ErrCapacity
	}
	// GR2's redirect reader has a 16-byte ticket buffer including NUL.
	var raw [10]byte
	for {
		rand.Read(raw[:])
		ticket := base64.RawURLEncoding.EncodeToString(raw[:])
		if _, taken := h.grants[ticket]; !taken {
			h.grants[ticket] = grant{peer, username, now.Add(h.Lifetime)}
			return ticket, nil
		}
	}
}

// Redeem consumes a ticket issued to peer and returns its account name.
func (h *Handoffs) Redeem(peer, ticket string) (string, bool) {
	h.prune()
	g, ok := h.grants[ticket]
	if !ok || g.peer != peer {
		return "", false
	}
	delete(h.grants, ticket)
	return g.username, true
}

// AccountStatistics is one account's ranked totals in a native ranking store
// (a row of LadderStore.account_statistics in the Python service).
type AccountStatistics struct {
	Rank int64
	// Name is the account's display spelling.
	Name                               string
	RoundsPlayed                       int64
	TeamWins, Kills, TeamKills, Deaths int64
}

// RankingStore is the native ranking store that QueryReply hands to a title.
type RankingStore interface {
	// AccountStatistics returns an account's ranked totals for a product,
	// in one mode ("" for all modes), or nil when it has none.
	AccountStatistics(ctx context.Context, account, product, mode string) (*AccountStatistics, error)
}

// StoreRanker is implemented by titles whose ranking tables can be built
// from a native ranking store (GR2's gr2_ladder.ranking_table).
type StoreRanker interface {
	StoreRankingTable(ctx context.Context, fields []gs.Value, username string, store RankingStore) ([]gs.Value, error)
}

// QueryReply answers a proxy ranking query (operation 0x501). rankings is the
// optional native ranking store; nil disables it.
func QueryReply(ctx context.Context, profile game.Profile, fields []gs.Value, username string, rankings RankingStore) ([]gs.Value, error) {
	if len(fields) != 3 {
		return nil, errors.New("unsupported proxy query")
	}
	operation, err := UnsignedValue(fields[0], 16)
	if err != nil {
		return nil, err
	}
	if operation != 0x501 {
		return nil, errors.New("unsupported proxy query")
	}
	if _, err := UnsignedValue(fields[1], 32); err != nil {
		return nil, err
	}
	if !fields[2].IsList() {
		return nil, errors.New("invalid proxy query payload")
	}
	query := fields[2].Items
	var table []gs.Value
	ranker, native := profile.(StoreRanker)
	switch {
	case rankings != nil && native:
		table, err = ranker.StoreRankingTable(ctx, query, username, rankings)
	case profile.MatchLadder() != nil:
		table, err = profile.LadderRankingTable(ctx, query, username)
	default:
		table, err = profile.RankingTable(query, username)
	}
	if err != nil {
		return nil, err
	}
	// 0x004c6a70 reconstructs the SDK result and appends the transport
	// correlation ID. Do not put the application's separate ID in its place.
	return []gs.Value{fields[0], fields[1], gs.L(gs.S("38"), gs.L(table...))}, nil
}
