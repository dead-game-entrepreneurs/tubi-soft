package proxy_test

// Ports of tests/test_proxy.py (internal/proxy/proxy_test.go). Ranking-source
// selection moved to the title's Rankings hook.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/proxy"
)

// gr2Rankings copies the GR2 adapter's ranking-table validation (the Python
// service's games/gr2.py) for these tests.
func gr2Rankings(_ context.Context, fields []gs.Value, _ string) ([]gs.Value, error) {
	if len(fields) != 2 || !fields[0].Is("1") || !fields[1].IsList() || len(fields[1].Items) != 6 {
		return nil, errors.New("unsupported GR2 ranking request")
	}
	query := fields[1].Items
	for _, i := range []int{0, 2} {
		if _, err := proxy.UnsignedValue(query[i], 32); err != nil {
			return nil, err
		}
	}
	ladder, err := proxy.UnsignedValue(query[3], 32)
	if err != nil {
		return nil, err
	}
	invalid := errors.New("unsupported GR2 ranking selection")
	if !query[1].Is("GHOSTRECON2PS2") || ladder > 4 || !query[4].IsList() || len(query[4].Items) != 2 {
		return nil, invalid
	}
	selection, err := proxy.UnsignedValue(query[4].Items[0], 32)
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
		_, err := proxy.Unsigned(tc.value, tc.bits)
		if tc.ok {
			assert.NoError(t, err, "Unsigned(%q, %d)", tc.value, tc.bits)
		} else {
			assert.Error(t, err, "Unsigned(%q, %d)", tc.value, tc.bits)
		}
	}
	_, err := proxy.UnsignedValue(gs.B([]byte("1")), 32)
	assert.Error(t, err, "binary value accepted")
}

func TestProxyLoginRedeemsOnlyTheSelectedAccountsPeerAndVersionGrant(t *testing.T) {
	h := proxy.NewHandoffs()
	require.False(t, h.ConsumeLogin("192.0.2.1", "first", "GR2PS21.0"), "unauthorized login consumed")
	for _, username := range []string{"first", "second"} {
		require.NoError(t, h.AuthorizeLogin("192.0.2.1", username, "GR2PS21.0"))
	}
	for _, c := range [][3]string{{"192.0.2.2", "first", "GR2PS21.0"}, {"192.0.2.1", "unselected", "GR2PS21.0"},
		{"192.0.2.1", "first", "a-password"}} {
		require.False(t, h.ConsumeLogin(c[0], c[1], c[2]), "consumed %v", c)
	}
	require.True(t, h.ConsumeLogin("192.0.2.1", "FIRST", "GR2PS21.0"), "case-folded login not consumed")
	require.False(t, h.ConsumeLogin("192.0.2.1", "first", "GR2PS21.0"), "login consumed twice")
	require.True(t, h.ConsumeLogin("192.0.2.1", "second", "GR2PS21.0"), "second login not consumed")
}

func fixedClock(start time.Time) (*time.Time, func() time.Time) {
	now := start
	return &now, func() time.Time { return now }
}

func TestProxyLoginGrantsExpireAndShareTheTicketCapacityBound(t *testing.T) {
	now, clock := fixedClock(time.Unix(100, 0))
	h := proxy.NewHandoffs()
	h.Limit, h.Lifetime, h.Now = 1, 5*time.Second, clock
	require.NoError(t, h.AuthorizeLogin("192.0.2.1", "first", "GR2PS21.0"))
	require.Error(t, h.AuthorizeLogin("192.0.2.1", "second", "GR2PS21.0"), "capacity exceeded")
	_, err := h.Issue("192.0.2.1", "first")
	require.Error(t, err, "ticket capacity exceeded")
	*now = now.Add(5 * time.Second)
	require.False(t, h.ConsumeLogin("192.0.2.1", "first", "GR2PS21.0"), "expired login consumed")
	_, err = h.Issue("192.0.2.1", "first")
	require.NoError(t, err)
}

func TestTicketsAreSingleUsePeerBoundAndKeepAccountsAtOneIPSeparate(t *testing.T) {
	h := proxy.NewHandoffs()
	first, err := h.Issue("192.0.2.1", "first")
	require.NoError(t, err)
	second, err := h.Issue("192.0.2.1", "second")
	require.NoError(t, err)
	require.NotEqual(t, first, second)
	require.LessOrEqual(t, len(first), 15, "ticket %q", first)
	_, ok := h.Redeem("192.0.2.2", first)
	require.False(t, ok, "redeemed from another peer")
	name, ok := h.Redeem("192.0.2.1", second)
	require.True(t, ok)
	require.Equal(t, "second", name)
	name, ok = h.Redeem("192.0.2.1", first)
	require.True(t, ok)
	require.Equal(t, "first", name)
	_, ok = h.Redeem("192.0.2.1", first)
	require.False(t, ok, "ticket redeemed twice")
}

func TestHandoffsExpireAndAreBounded(t *testing.T) {
	now, clock := fixedClock(time.Unix(100, 0))
	h := proxy.NewHandoffs()
	h.Limit, h.Lifetime, h.Now = 1, 5*time.Second, clock
	expired, err := h.Issue("192.0.2.1", "first")
	require.NoError(t, err)
	_, err = h.Issue("192.0.2.1", "second")
	require.ErrorIs(t, err, proxy.ErrCapacity)
	*now = now.Add(5 * time.Second)
	_, ok := h.Redeem("192.0.2.1", expired)
	require.False(t, ok, "expired ticket redeemed")
	_, err = h.Issue("192.0.2.1", "second")
	require.NoError(t, err)
}

func TestDirectoryDoesNotAcceptUnadvertisedServersOrOtherServices(t *testing.T) {
	d := proxy.NewDirectory([]string{"ladderquery"}, "192.0.2.1", 30010)
	for _, fields := range [][]gs.Value{
		{gs.S("2"), gs.L(gs.S("1"))},
		{gs.L(gs.S("3"), gs.S("1"))},
		{gs.S("1"), gs.L(gs.S("unknown"), gs.S("0"), gs.S("0"))},
		{gs.S("1"), gs.L(gs.S("ladderquery"), gs.S("1"), gs.S("0"))},
		{gs.S("1"), gs.L(gs.L(), gs.S("0"), gs.S("0"))},
	} {
		_, err := d.Reply(fields)
		assert.Error(t, err, "accepted %v", fields)
	}
	reply, err := d.Reply([]gs.Value{gs.S("1"), gs.L(gs.S("ladderquery"), gs.S("0"), gs.S("0"))})
	want := []gs.Value{gs.S("38"), gs.L(gs.S("1"), gs.L(gs.S("ladderquery"), gs.S("0"), gs.S("0"),
		gs.L(gs.L(gs.S("1"), gs.S("192.0.2.1"), gs.S("30010")))))}
	require.NoError(t, err)
	require.True(t, gs.EqualValues(reply, want), "lookup %v", reply)
	for _, operation := range []string{"3", "4"} {
		reply, err := d.Reply([]gs.Value{gs.L(gs.S(operation), gs.S("1"))})
		require.NoError(t, err, "notification %s", operation)
		require.Nil(t, reply, "notification %s answered", operation)
	}
	reply, err = d.Reply([]gs.Value{gs.S("2"), gs.L(gs.S("1"))})
	require.NoError(t, err)
	require.True(t, gs.EqualValues(reply, []gs.Value{gs.S("38"), gs.L(gs.S("2"), gs.L(gs.S("1")))}), "selection %v", reply)
	_, err = d.Reply([]gs.Value{gs.S("2"), gs.L(gs.S("999"))})
	require.Error(t, err, "unknown server selected")
	_, err = d.Reply([]gs.Value{gs.S("3"), gs.L(gs.S("1"))})
	require.Error(t, err, "native notification has one list")
	_, err = proxy.NewDirectory(nil, "192.0.2.1", 30000).Reply(
		[]gs.Value{gs.S("1"), gs.L(gs.S("ladderquery"), gs.S("0"), gs.S("0"))})
	require.Error(t, err, "XIII advertised a proxy service")
}

func TestQueryKeepsTransportIDAndReturnsNoInventedRows(t *testing.T) {
	ctx := context.Background()
	result, err := proxy.QueryReply(ctx, query(), "fixture", gr2Rankings)
	require.NoError(t, err)
	// 0x004f4980 stores the first table integer at +8; 0x004f4de0 returns it
	// as the completion ID. 900 is the application query, while 17 is the
	// independent transport request ID.
	want := []gs.Value{gs.S("1281"), gs.S("17"), gs.L(gs.S("38"),
		gs.L(gs.S("1"), gs.L(gs.S("900"), gs.S("0"), gs.L(), gs.L())))}
	require.True(t, gs.EqualValues(result, want), "got %v", result)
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
	invalid = append(invalid, query()[:2])
	for _, candidate := range invalid {
		_, err := proxy.QueryReply(ctx, candidate, "fixture", gr2Rankings)
		assert.Error(t, err, "accepted %v", candidate)
	}
}

func TestQueryEnvelopeIsCheckedBeforeTheTitlesRankings(t *testing.T) {
	ctx := context.Background()
	var gotFields []gs.Value
	var gotUser string
	rankings := func(_ context.Context, fields []gs.Value, username string) ([]gs.Value, error) {
		gotFields, gotUser = fields, username
		return []gs.Value{gs.S("table")}, nil
	}
	bad := query()
	bad[0] = gs.S("1282")
	_, err := proxy.QueryReply(ctx, bad, "fixture", rankings)
	require.Error(t, err)
	require.Nil(t, gotFields, "operation 0x502 reached the rankings")
	result, err := proxy.QueryReply(ctx, query(), "fixture", rankings)
	require.NoError(t, err)
	require.True(t, gs.EqualValues(gotFields, query()[2].Items), "rankings got %v", gotFields)
	require.Equal(t, "fixture", gotUser)
	require.True(t, gs.EqualValues(result, []gs.Value{gs.S("1281"), gs.S("17"), gs.L(gs.S("38"), gs.L(gs.S("table")))}),
		"result %v", result)
}
