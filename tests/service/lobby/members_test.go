package lobby_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/lobbytest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
)

type friendsOf map[string]string

func (f friendsOf) IsFriend(owner, target string) bool { return f[owner] == target }

func membersParent(t *testing.T, h *lobbytest.Harness, players int) gs.Value {
	t.Helper()
	record, err := h.Lobby.Codec().ParentLobby(players)
	require.NoError(t, err)
	return gs.L(record...)
}

type change struct {
	name, group string
	left        bool
	session     bool
}

// Parent-lobby members see each other, the hosted room and its owner's
// moves; friends learn of each change through MemberChanged.
func TestMembersAnnounceThemselvesTheirRoomsAndTheirDeparture(t *testing.T) {
	h := lobbytest.New(t, lobbytest.MembersInfo, lobbytest.MembersOptions())
	h.Lobby.AttachFriends(friendsOf{"guestfixture": "hostfixture"})
	var changes []change
	h.Locked(func() {
		service.Subscribe(h.RT, lobby.MemberChanged, func(c lobby.MemberChange) {
			changes = append(changes, change{c.Member.Name, c.Member.Group, c.Left, c.Session != nil})
		})
	})
	info := make([]byte, 24)
	host := h.PlainLobbyLogin(hostIP, "HostFixture")
	host.Send(0xd1, op("23", strs("1", "", "256")...)...)
	expectLobby(host, ok38("23", gs.L(strs("1", "")...)))
	expectLobby(host, []gs.Value{gs.S("53"), gs.L(gs.S("1"), gs.S("256"), membersParent(t, h, 1), gs.L())})
	host.Send(0xd1, op("42", gs.B(info))...)
	expectLobby(host, ok38("42"))
	host.Send(0xd1, op("12", lobbytest.MembersCreate("8")...)...)
	expectLobby(host, ok38("12", gs.L(strs("1000", "", "1")...)))

	guest := h.PlainLobbyLogin(guestIP, "GuestFixture")
	guest.Send(0xd1, op("23", strs("1", "", "256")...)...)
	expectLobby(guest, ok38("23", gs.L(strs("1", "")...)))
	_, fields := guest.Receive()
	require.True(t, fields[0].Is("53"), "parent %s", servicetest.Show(fields))
	require.True(t, fields[1].Items[2].Equal(membersParent(t, h, 2)), "parent %s", servicetest.Show(fields))
	require.Len(t, fields[1].Items[3].Items, 1, "parent %s", servicetest.Show(fields))
	require.True(t, fields[1].Items[3].Items[0].Items[2].Is("1000"), "parent %s", servicetest.Show(fields))
	expectLobby(guest, lobbytest.MemberEvent("HostFixture", "1000", hostIP, info))
	guest.Send(0xd1, op("42", gs.B(info))...)
	expectLobby(guest, ok38("42"))
	expectLobby(host, lobbytest.MemberEvent("GuestFixture", "1", guestIP, info))
	// Operation 106 finds a listed friend's room.
	guest.Send(0xd1, op("106", gs.S("HostFixture"))...)
	expectLobby(guest, []gs.Value{gs.S("106"), gs.L(gs.S("HostFixture"), gs.S("1000"))})
	host.Send(0xd1, op("106", gs.S("GuestFixture"))...)
	expectLobby(host, []gs.Value{gs.S("106"), gs.L(gs.S("GuestFixture"))})

	// Joining the room moves the guest and files the owner for it.
	guest.Send(0xd1, joinRequest(&lobby.Room{ID: 1000}, "1.0")...)
	expectLobby(guest, ok38("24", gs.L(strs("1000", "")...)))
	_, record := guest.Receive()
	require.True(t, record[0].Is("53"), "room record %s", servicetest.Show(record))
	require.True(t, record[1].Items[2].Items[13].Is("2"), "room record %s", servicetest.Show(record))
	expectLobby(guest, lobbytest.MemberEvent("HostFixture", "1000", hostIP, info))
	expectLobby(host, lobbytest.MemberEvent("GuestFixture", "1000", guestIP, info))
	h.Locked(func() {
		members := h.Lobby.InRoom(1000)
		require.Len(t, members, 2, "in room %v", members)
		require.Equal(t, "HostFixture", members[0].Name, "in room %v", members)
	})

	// The guest's connection closing leaves the room's list.
	guest.Close()
	expectLobby(host, []gs.Value{gs.S("51"), gs.L(gs.S("GuestFixture"), gs.S("1000"))})
	h.Locked(func() {
		members := h.Lobby.LobbyMembers()
		require.Len(t, members, 1, "members %v", members)
		require.Equal(t, "HostFixture", members[0].Name, "members %v", members)
	})
	// The owner leaving to the parent removes its room; it gets no 55 for
	// its own room.
	host.Send(0xd1, op("8", gs.S("1"))...)
	expectLobby(host, ok38("8", gs.L(gs.S("1"))))
	host.ExpectSilence(50 * time.Millisecond)
	want := []change{
		{"HostFixture", "1", false, true},
		{"HostFixture", "1000", false, true},
		{"GuestFixture", "1", false, true},
		{"GuestFixture", "1000", false, true},
		{"GuestFixture", "1000", true, true},
		{"HostFixture", "1000", true, true},
	}
	h.Locked(func() {
		require.Equal(t, want, changes)
		require.Nil(t, h.Lobby.ActiveRoom(1000), "room survived its owner leaving")
	})
}
