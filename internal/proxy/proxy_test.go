package proxy

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
)

// gr2Profile copies the GR2 adapter's ranking-table validation
// (the Python service's games/gr2.py) for these tests.
type gr2Profile struct{ game.Base }

func newGR2() *gr2Profile {
	p := &gr2Profile{game.NewBase(game.Info{
		Slug: "gr2", Product: "GHOSTRECON2PS2", DisplayName: "Ghost Recon 2", GameVersion: "1.0",
		SDKVersion: "GR2PS21.0", SupportsDiscovery: true, ProxyServices: []string{"ladderquery"},
	})}
	p.Bind(p)
	return p
}

func (p *gr2Profile) RankingTable(fields []gs.Value, _ string) ([]gs.Value, error) {
	if len(fields) != 2 || !fields[0].Is("1") || !fields[1].IsList() || len(fields[1].Items) != 6 {
		return nil, errors.New("unsupported GR2 ranking request")
	}
	query := fields[1].Items
	for _, i := range []int{0, 2} {
		if _, err := UnsignedValue(query[i], 32); err != nil {
			return nil, err
		}
	}
	ladder, err := UnsignedValue(query[3], 32)
	if err != nil {
		return nil, err
	}
	invalid := errors.New("unsupported GR2 ranking selection")
	if !query[1].Is(p.Meta.Product) || ladder > 4 || !query[4].IsList() || len(query[4].Items) != 2 {
		return nil, invalid
	}
	selection, err := UnsignedValue(query[4].Items[0], 32)
	if err != nil {
		return nil, err
	}
	if selection > 4 || !query[4].Items[1].IsList() || !query[5].IsList() || len(query[5].Items) != 3 {
		return nil, invalid
	}
	for _, part := range query[5].Items {
		if !part.IsList() {
			return nil, invalid
		}
	}
	return []gs.Value{gs.S("1"), gs.L(query[0], gs.S("0"), gs.L(), gs.L())}, nil
}

type xiiiProfile struct{ game.Base }

func newXIII() *xiiiProfile {
	p := &xiiiProfile{game.NewBase(game.Info{Slug: "xiii", Product: "XIIIPS2US", SupportsRooms: true})}
	p.Bind(p)
	return p
}

func query() []gs.Value {
	return []gs.Value{gs.S("1281"), gs.S("17"), gs.L(gs.S("1"), gs.L(
		gs.S("900"), gs.S("GHOSTRECON2PS2"), gs.S("0"), gs.S("1"),
		gs.L(gs.S("4"), gs.L(gs.S("Fixture"))), gs.L(gs.L(), gs.L(), gs.L())))}
}

func TestUnsigned(t *testing.T) {
	for _, tc := range []struct {
		value string
		bits  int
		ok    bool
	}{
		{"0", 32, true}, {"4294967295", 32, true}, {"4294967296", 32, false}, {"65535", 16, true},
		{"65536", 16, false}, {"", 32, false}, {"-1", 32, false}, {"+1", 32, false}, {" 1", 32, false},
		{"00000000001", 32, false}, {"１", 32, false},
	} {
		if _, err := Unsigned(tc.value, tc.bits); (err == nil) != tc.ok {
			t.Errorf("Unsigned(%q, %d) error %v", tc.value, tc.bits, err)
		}
	}
	if _, err := UnsignedValue(gs.B([]byte("1")), 32); err == nil {
		t.Error("binary value accepted")
	}
}

func TestProxyLoginRedeemsOnlyTheSelectedAccountsPeerAndVersionGrant(t *testing.T) {
	h := NewHandoffs()
	if h.ConsumeLogin("192.0.2.1", "first", "GR2PS21.0") {
		t.Fatal("unauthorized login consumed")
	}
	for _, username := range []string{"first", "second"} {
		if err := h.AuthorizeLogin("192.0.2.1", username, "GR2PS21.0"); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range [][3]string{{"192.0.2.2", "first", "GR2PS21.0"}, {"192.0.2.1", "unselected", "GR2PS21.0"},
		{"192.0.2.1", "first", "a-password"}} {
		if h.ConsumeLogin(c[0], c[1], c[2]) {
			t.Fatalf("consumed %v", c)
		}
	}
	if !h.ConsumeLogin("192.0.2.1", "FIRST", "GR2PS21.0") {
		t.Fatal("case-folded login not consumed")
	}
	if h.ConsumeLogin("192.0.2.1", "first", "GR2PS21.0") {
		t.Fatal("login consumed twice")
	}
	if !h.ConsumeLogin("192.0.2.1", "second", "GR2PS21.0") {
		t.Fatal("second login not consumed")
	}
}

func fixedClock(start time.Time) (*time.Time, func() time.Time) {
	now := start
	return &now, func() time.Time { return now }
}

func TestProxyLoginGrantsExpireAndShareTheTicketCapacityBound(t *testing.T) {
	now, clock := fixedClock(time.Unix(100, 0))
	h := NewHandoffs()
	h.Limit, h.Lifetime, h.Now = 1, 5*time.Second, clock
	if err := h.AuthorizeLogin("192.0.2.1", "first", "GR2PS21.0"); err != nil {
		t.Fatal(err)
	}
	if err := h.AuthorizeLogin("192.0.2.1", "second", "GR2PS21.0"); err == nil {
		t.Fatal("capacity exceeded")
	}
	if _, err := h.Issue("192.0.2.1", "first"); err == nil {
		t.Fatal("ticket capacity exceeded")
	}
	*now = now.Add(5 * time.Second)
	if h.ConsumeLogin("192.0.2.1", "first", "GR2PS21.0") {
		t.Fatal("expired login consumed")
	}
	if _, err := h.Issue("192.0.2.1", "first"); err != nil {
		t.Fatal(err)
	}
}

func TestTicketsAreSingleUsePeerBoundAndKeepAccountsAtOneIPSeparate(t *testing.T) {
	h := NewHandoffs()
	first, err := h.Issue("192.0.2.1", "first")
	if err != nil {
		t.Fatal(err)
	}
	second, err := h.Issue("192.0.2.1", "second")
	if err != nil {
		t.Fatal(err)
	}
	if first == second || len(first) > 15 {
		t.Fatalf("tickets %q %q", first, second)
	}
	if _, ok := h.Redeem("192.0.2.2", first); ok {
		t.Fatal("redeemed from another peer")
	}
	if name, ok := h.Redeem("192.0.2.1", second); !ok || name != "second" {
		t.Fatalf("second redeemed as %q %v", name, ok)
	}
	if name, ok := h.Redeem("192.0.2.1", first); !ok || name != "first" {
		t.Fatalf("first redeemed as %q %v", name, ok)
	}
	if _, ok := h.Redeem("192.0.2.1", first); ok {
		t.Fatal("ticket redeemed twice")
	}
}

func TestHandoffsExpireAndAreBounded(t *testing.T) {
	now, clock := fixedClock(time.Unix(100, 0))
	h := NewHandoffs()
	h.Limit, h.Lifetime, h.Now = 1, 5*time.Second, clock
	expired, err := h.Issue("192.0.2.1", "first")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Issue("192.0.2.1", "second"); !errors.Is(err, ErrCapacity) {
		t.Fatalf("got %v", err)
	}
	*now = now.Add(5 * time.Second)
	if _, ok := h.Redeem("192.0.2.1", expired); ok {
		t.Fatal("expired ticket redeemed")
	}
	if _, err := h.Issue("192.0.2.1", "second"); err != nil {
		t.Fatal(err)
	}
}

func TestDirectoryDoesNotAcceptUnadvertisedServersOrOtherServices(t *testing.T) {
	d := NewDirectory(newGR2(), "192.0.2.1", 30010)
	for _, fields := range [][]gs.Value{
		{gs.S("2"), gs.L(gs.S("1"))},
		{gs.L(gs.S("3"), gs.S("1"))},
		{gs.S("1"), gs.L(gs.S("unknown"), gs.S("0"), gs.S("0"))},
		{gs.S("1"), gs.L(gs.S("ladderquery"), gs.S("1"), gs.S("0"))},
		{gs.S("1"), gs.L(gs.L(), gs.S("0"), gs.S("0"))},
	} {
		if _, err := d.Reply(fields); err == nil {
			t.Errorf("accepted %v", fields)
		}
	}
	reply, err := d.Reply([]gs.Value{gs.S("1"), gs.L(gs.S("ladderquery"), gs.S("0"), gs.S("0"))})
	want := []gs.Value{gs.S("38"), gs.L(gs.S("1"), gs.L(gs.S("ladderquery"), gs.S("0"), gs.S("0"),
		gs.L(gs.L(gs.S("1"), gs.S("192.0.2.1"), gs.S("30010")))))}
	if err != nil || !gs.EqualValues(reply, want) {
		t.Fatalf("lookup %v %v", reply, err)
	}
	for _, operation := range []string{"3", "4"} {
		if reply, err := d.Reply([]gs.Value{gs.L(gs.S(operation), gs.S("1"))}); reply != nil || err != nil {
			t.Fatalf("notification %s answered %v %v", operation, reply, err)
		}
	}
	reply, err = d.Reply([]gs.Value{gs.S("2"), gs.L(gs.S("1"))})
	if err != nil || !gs.EqualValues(reply, []gs.Value{gs.S("38"), gs.L(gs.S("2"), gs.L(gs.S("1")))}) {
		t.Fatalf("selection %v %v", reply, err)
	}
	if _, err := d.Reply([]gs.Value{gs.S("2"), gs.L(gs.S("999"))}); err == nil {
		t.Fatal("unknown server selected")
	}
	if _, err := d.Reply([]gs.Value{gs.S("3"), gs.L(gs.S("1"))}); err == nil {
		t.Fatal("native notification has one list")
	}
	if _, err := NewDirectory(newXIII(), "192.0.2.1", 30000).Reply(
		[]gs.Value{gs.S("1"), gs.L(gs.S("ladderquery"), gs.S("0"), gs.S("0"))}); err == nil {
		t.Fatal("XIII advertised a proxy service")
	}
}

func TestQueryKeepsTransportIDAndReturnsNoInventedRows(t *testing.T) {
	ctx := context.Background()
	gr2 := newGR2()
	result, err := QueryReply(ctx, gr2, query(), "fixture", nil)
	if err != nil {
		t.Fatal(err)
	}
	// 0x004f4980 stores the first table integer at +8; 0x004f4de0 returns it
	// as the completion ID. 900 is the application query, while 17 is the
	// independent transport request ID.
	want := []gs.Value{gs.S("1281"), gs.S("17"), gs.L(gs.S("38"),
		gs.L(gs.S("1"), gs.L(gs.S("900"), gs.S("0"), gs.L(), gs.L())))}
	if !gs.EqualValues(result, want) {
		t.Fatalf("got %v", result)
	}
	var invalid [][]gs.Value
	for _, c := range []struct {
		index int
		value gs.Value
	}{{0, gs.S("999")}, {1, gs.S("-1")}, {1, gs.S("4294967296")}, {2, gs.B([]byte("opaque"))}} {
		candidate := query()
		candidate[c.index] = c.value
		invalid = append(invalid, candidate)
	}
	for _, c := range []struct {
		index int
		value gs.Value
	}{{0, gs.S("-1")}, {1, gs.S("XIIIPS2US")}, {2, gs.S("invalid")}, {3, gs.S("5")}, {4, gs.L()},
		{5, gs.L(gs.L(), gs.L())}} {
		candidate := query()
		candidate[2].Items[1].Items[c.index] = c.value
		invalid = append(invalid, candidate)
	}
	for _, candidate := range invalid {
		if _, err := QueryReply(ctx, gr2, candidate, "fixture", nil); err == nil {
			t.Errorf("accepted %v", candidate)
		}
	}
	if _, err := QueryReply(ctx, newXIII(), query(), "fixture", nil); err == nil {
		t.Fatal("XIII answered a ranking query")
	}
}

// Ranking-source selection: native store, then stored ladder, then the title's
// default table.

type storeRanker struct {
	*gr2Profile
	store RankingStore
}

func (p *storeRanker) StoreRankingTable(_ context.Context, _ []gs.Value, _ string, store RankingStore) ([]gs.Value, error) {
	p.store = store
	return []gs.Value{gs.S("native")}, nil
}

type laddered struct {
	*gr2Profile
}

type ladder struct{}

func (ladder) Provisional(context.Context, []gs.Value, gs.Value) (any, error) { return nil, nil }
func (ladder) Record(context.Context, []gs.Value, gs.Value) (any, error)      { return nil, nil }

func (laddered) MatchLadder() game.Ladder { return ladder{} }
func (laddered) LadderRankingTable(context.Context, []gs.Value, string) ([]gs.Value, error) {
	return []gs.Value{gs.S("ladder")}, nil
}

type rankings struct{}

func (rankings) AccountStatistics(context.Context, string, string, string) (*AccountStatistics, error) {
	return nil, nil
}

func TestQueryRankingSource(t *testing.T) {
	ctx := context.Background()
	table := func(result []gs.Value) string { return result[2].Items[1].Items[0].Text }
	native := &storeRanker{gr2Profile: newGR2()}
	result, err := QueryReply(ctx, native, query(), "fixture", rankings{})
	if err != nil || table(result) != "native" || native.store == nil {
		t.Fatalf("native store: %v %v", result, err)
	}
	// Without a configured store the title's own table answers.
	result, err = QueryReply(ctx, &storeRanker{gr2Profile: newGR2()}, query(), "fixture", nil)
	if err != nil || table(result) != "1" {
		t.Fatalf("no store: %v %v", result, err)
	}
	result, err = QueryReply(ctx, laddered{newGR2()}, query(), "fixture", rankings{})
	if err != nil || table(result) != "ladder" {
		t.Fatalf("stored ladder: %v %v", result, err)
	}
}
