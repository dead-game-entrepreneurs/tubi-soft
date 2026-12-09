package relay_test

// Sign-in NAT proofs: a proof from a signed-in player that is not a relay
// peer yet (BiA, EiB and R6 run NAT discovery once at sign-in, before the
// parent lobby) is held for its account and address until operation 42,
// sign-out or SignInDuration (docs/services/relay.md, step 1).

import (
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/bia"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/nat"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/relaytest"
)

const earlyIP = "192.0.2.30"

func (a *admission) signIn(name, address string) {
	a.lobby.Sessions = append(a.lobby.Sessions, lobby.Member{IP: address, User: storage.Fold(name)})
}

func (a *admission) signInProof(name string, port int) (netip.AddrPort, bool) {
	return a.relay.Observe(nat.Request{Username: name, Product: rod.Info.Product, SDK: rod.Info.SDKVersion},
		endpoint(earlyIP, port))
}

func (a *admission) leaseState(port int) (leased, confirmed bool) {
	a.relay.Sweep()
	return a.relay.Lease(port)
}

func TestSignInProofIsHeldUntilOperation42(t *testing.T) {
	a := newAdmission(t)
	_, ok := a.signInProof("Early", 41000)
	require.False(t, ok, "proof without a signed-in session")
	a.signIn("Early", earlyIP)
	mapped, ok := a.signInProof("Early", 41000)
	require.True(t, ok, "sign-in proof declined")
	require.Equal(t, "203.0.113.9", mapped.Addr().String(), "187 reports the relay address")
	port := int(mapped.Port())
	again, ok := a.signInProof("EARLY", 41000)
	require.True(t, ok)
	require.Equal(t, mapped, again, "a repeated proof reuses the lease")

	// No presence can claim it but the player's own.
	_, err := a.relay.Confirm(lobby.Peer{Name: "Early", Address: earlyIP}, relayPlayerInfo("203.0.113.9", port))
	require.ErrorIs(t, err, relay.ErrNoProof, "confirmed without a relay peer")
	_, err = a.relay.Confirm(relaytest.Peer(a.guest), relayPlayerInfo("203.0.113.9", port))
	require.ErrorIs(t, err, relay.ErrNoProof, "another player confirmed it")

	// Minutes later (past the 30 s of a lobby proof) the parent join's
	// operation 42 confirms it.
	a.clock = a.clock.Add(10 * time.Minute)
	leased, confirmed := a.leaseState(port)
	require.True(t, leased, "held lease expired")
	require.False(t, confirmed, "held lease confirmed")
	m := a.member("Early", earlyIP)
	m.Info = relayPlayerInfo("203.0.113.9", port)
	_, err = a.relay.Confirm(relaytest.Peer(m), m.Info)
	require.NoError(t, err)
	_, confirmed = a.leaseState(port)
	require.True(t, confirmed, "lease not confirmed")
	require.Equal(t, 1, a.relay.Leases())
}

func TestSignInLeaseEndsAtSignOutOrAfterSignInDuration(t *testing.T) {
	a := newAdmission(t)
	a.signIn("Leaver", earlyIP)
	mapped, ok := a.signInProof("Leaver", 41000)
	require.True(t, ok)
	a.lobby.SignOut(earlyIP, "Leaver")
	leased, _ := a.leaseState(int(mapped.Port()))
	require.False(t, leased, "lease survived sign-out")

	a.signIn("Idle", earlyIP)
	mapped, ok = a.signInProof("Idle", 41001)
	require.True(t, ok)
	a.clock = a.clock.Add(relay.SignInDuration)
	leased, _ = a.leaseState(int(mapped.Port()))
	require.True(t, leased, "lease expired at the cap")
	a.clock = a.clock.Add(time.Second)
	leased, _ = a.leaseState(int(mapped.Port()))
	require.False(t, leased, "lease survived the cap")
}

// A NAT claim proves no account (another client behind the same address can
// name it), so the oldest held proof stays until operation 42 picks one.
func TestHeldProofSurvivesALaterClaimUntilOperation42(t *testing.T) {
	a := newAdmission(t)
	a.signIn("Early", earlyIP)
	first, ok := a.signInProof("Early", 41000)
	require.True(t, ok)
	claim, ok := a.signInProof("Early", 41001)
	require.True(t, ok)
	latest, ok := a.signInProof("Early", 41002)
	require.True(t, ok)
	require.NotEqual(t, first.Port(), latest.Port())
	for port, want := range map[uint16]bool{first.Port(): true, claim.Port(): false, latest.Port(): true} {
		leased, _ := a.relay.Lease(int(port))
		require.Equal(t, want, leased, "lease %d", port)
	}

	m := a.member("Early", earlyIP)
	m.Info = relayPlayerInfo("203.0.113.9", int(first.Port()))
	_, err := a.relay.Confirm(relaytest.Peer(m), m.Info)
	require.NoError(t, err, "the original proof was lost")
	_, confirmed := a.relay.Lease(int(first.Port()))
	require.True(t, confirmed)
	require.Equal(t, 1, a.relay.Leases(), "the unpicked candidate survived")
}

// A player whose parent membership ends while it stays signed in (leaving
// the lobby, or EiB moving to the other lobby type) keeps its lease pending;
// its next presence confirms it again.
func TestLeaseOutlivesAParentRejoinWhileSignedIn(t *testing.T) {
	a := newAdmission(t)
	a.signIn(a.host.Name, a.host.Address)
	hp := a.admitted(a.host, 41000)
	a.lobby.Leave(a.host)
	leased, confirmed := a.leaseState(hp)
	require.True(t, leased, "lease released while signed in")
	require.False(t, confirmed, "departed presence still confirmed")

	rejoined := a.member(a.host.Name, a.host.Address)
	canonical, err := a.relay.Confirm(relaytest.Peer(rejoined), relayPlayerInfo("203.0.113.9", hp))
	require.NoError(t, err)
	require.Equal(t, relayPlayerInfo("203.0.113.9", hp), canonical)
	_, confirmed = a.leaseState(hp)
	require.True(t, confirmed, "rejoined presence not confirmed")

	// Gone from the lobby and signed out: released.
	a.lobby.Leave(rejoined)
	a.lobby.SignOut(a.host.Address, a.host.Name)
	leased, _ = a.leaseState(hp)
	require.False(t, leased, "lease survived sign-out")
}

// With NATOwnAddress (Brothers in Arms) NAT reports the client's own
// address with its lease port, Confirm accepts a record naming it and stores
// the relay endpoint.
func TestOwnAddressNATReply(t *testing.T) {
	rt := relaytest.NewRuntime()
	lob := &relaytest.Lobby{Rooms: map[int]*lobby.Room{},
		Sessions: []lobby.Member{{IP: earlyIP, User: "early"}, {IP: "192.0.2.40", User: "other"}}}
	cfg := &relay.Config{Bind: netip.MustParseAddr("127.0.0.1"), Address: netip.MustParseAddr("203.0.113.9"),
		First: 30400, Last: 30403}
	r := relay.New(rt, cfg, lob, bia.RelayCodec{})
	for port := cfg.First; port <= cfg.Last; port++ {
		r.SetWriter(port, &sink{})
	}
	observe := func(name, address string) netip.AddrPort {
		mapped, ok := r.Observe(nat.Request{Username: name, Product: rod.Info.Product, SDK: rod.Info.SDKVersion},
			endpoint(address, 41000))
		require.True(t, ok, "%s: proof declined", name)
		require.Equal(t, address, mapped.Addr().String(), "%s: NAT address", name)
		return mapped
	}
	mapped := observe("Early", earlyIP)
	other := observe("Other", "192.0.2.40")
	record := func(endpoint netip.AddrPort) []byte {
		info, err := bia.RelayCodec{}.WithPlayerEndpoint(make([]byte, bia.PlayerInfoBytes), endpoint)
		require.NoError(t, err)
		return info
	}
	early := &lobby.LobbyMember{Name: "Early", Address: earlyIP, Group: "1", Lobby: "1"}
	lob.Members = append(lob.Members, early)
	_, err := r.Confirm(relaytest.Peer(early), record(netip.AddrPortFrom(other.Addr(), mapped.Port())))
	require.ErrorIs(t, err, relay.ErrNoProof, "another address confirmed")
	canonical, err := r.Confirm(relaytest.Peer(early), record(mapped))
	require.NoError(t, err)
	require.Equal(t, record(netip.AddrPortFrom(cfg.Address, mapped.Port())), canonical, "canonical record")
	// The relay-address form is accepted too.
	_, err = r.Confirm(relaytest.Peer(early), record(netip.AddrPortFrom(cfg.Address, mapped.Port())))
	require.NoError(t, err)
}

// TestAnonymousProofsLetConsolesShareAnAddress: lookups without a username (XIII) are held
// for their address, one lease per console, and each account claims the port it publishes.
func TestAnonymousProofsLetConsolesShareAnAddress(t *testing.T) {
	a := newAdmission(t)
	anonymous := func(port int) (netip.AddrPort, bool) {
		return a.relay.Observe(nat.Request{Product: rod.Info.Product, SDK: rod.Info.SDKVersion}, endpoint(earlyIP, port))
	}
	_, ok := anonymous(41000)
	require.False(t, ok, "proof with nobody signed in")
	a.signIn("Early", earlyIP)
	a.signIn("Other", earlyIP)
	first, ok := anonymous(41000)
	require.True(t, ok, "first console's proof declined")
	second, ok := anonymous(41001)
	require.True(t, ok, "second console's proof declined")
	require.NotEqual(t, first.Port(), second.Port(), "consoles share a lease")
	again, _ := anonymous(41000)
	require.Equal(t, first, again, "a repeated proof reuses its lease")

	early := a.member("Early", earlyIP)
	early.Info = relayPlayerInfo("203.0.113.9", int(first.Port()))
	_, err := a.relay.Confirm(relaytest.Peer(early), early.Info)
	require.NoError(t, err, "first console claims its lease")
	other := a.member("Other", earlyIP)
	_, err = a.relay.Confirm(relaytest.Peer(other), relayPlayerInfo("203.0.113.9", int(first.Port())))
	require.Error(t, err, "a claimed lease taken by another account")
	other.Info = relayPlayerInfo("203.0.113.9", int(second.Port()))
	_, err = a.relay.Confirm(relaytest.Peer(other), other.Info)
	require.NoError(t, err, "second console claims its own lease")
	require.Equal(t, 2, a.relay.Leases())
}
