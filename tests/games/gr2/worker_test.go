package gr2_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/gr2"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/xiii"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

// Ported from tests/test_gr2_worker.py: dedicated GR2 discovery/join and
// worker expiry, using synthetic local state, on the GR2 title composed with
// a worker directory.

func roomsCodec() *gr2.LobbyCodec { return gr2.NewLobbyCodec(gr2.Info, true) }

func workerRecord(now float64, changes map[string]any) map[string]any {
	value := map[string]any{"schema": gr2.WorkerSchema, "run_id": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "updated": now,
		"ready": true, "map": "st01_map", "mode": "assault", "address": "192.0.2.1", "port": 3659,
		"capacity": 8, "players": 0, "description": hexZeros(84)}
	maps.Copy(value, changes)
	return value
}

func hexZeros(n int) string {
	b := make([]byte, 2*n)
	for i := range b {
		b[i] = '0'
	}
	return string(b)
}

func writeRecord(t *testing.T, path string, value map[string]any) {
	t.Helper()
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, raw, 0o600))
}

func at(seconds float64) time.Time { return time.Unix(0, int64(seconds*1e9)) }

func workerPath(t *testing.T) string { return filepath.Join(t.TempDir(), "worker.json") }

// newHarness composes GR2 with the worker directory at path.
func newHarness(t *testing.T, path string) *titletest.Harness {
	return titletest.New(t, gr2.Definition(), nil, titletest.WithEnv(map[string]string{gr2.WorkerStateSetting: path}))
}

// registry is GR2's lobby reading the worker file with a fixed clock; the
// tests call the lobby's registry API directly under its lock.
func registry(t *testing.T, path string, now *float64) *titletest.Harness {
	h := newHarness(t, path)
	h.Locked(func() {
		h.Title.Lobby.Options().Dedicated = func() *lobby.Dedicated { return gr2.ReadWorker(path, gr2.Info, at(*now)) }
	})
	return h
}

func children(t *testing.T, h *titletest.Harness) []gs.Value {
	t.Helper()
	var list []gs.Value
	h.Locked(func() {
		var err error
		list, err = h.Title.Lobby.Children("")
		require.NoError(t, err)
	})
	return list
}

func activeRoom(h *titletest.Harness, id int) *lobby.Room {
	var room *lobby.Room
	h.Locked(func() { room = h.Title.Lobby.ActiveRoom(id) })
	return room
}

// removals records removed room IDs.
func removals(h *titletest.Harness) *[]int {
	var removed []int
	h.Locked(func() {
		service.Subscribe(h.RT, lobby.RoomRemoved, func(r *lobby.Room) { removed = append(removed, r.ID) })
	})
	return &removed
}

func u32(b []byte, offset int) uint32 { return binary.LittleEndian.Uint32(b[offset:]) }

// mapName is the canonical name for selector index, built apart from gr2.MapIDs.
func mapName(index int) string { return fmt.Sprintf("st%02d_map", index+1) }

func TestRoundReportIsScopedToGR2AndTheJoinedDedicatedRoom(t *testing.T) {
	path := workerPath(t)
	writeRecord(t, path, workerRecord(100, nil))
	now := 100.0
	h := registry(t, path, &now)
	roomID, _ := strconv.Atoi(children(t, h)[0].Items[2].Text)
	room := activeRoom(h, roomID)
	id := strconv.Itoa(roomID)
	c := roomsCodec()
	require.NoError(t, c.GameTransition(room, []gs.Value{gs.S(id)}))
	for _, fields := range [][]gs.Value{nil, {gs.S("1")}, {gs.L(gs.S(id))}, {gs.S(id), gs.S("extra")}, {gs.B([]byte("1000"))}} {
		require.Error(t, c.GameTransition(room, fields), "fields %s accepted", servicetest.Show(fields))
	}
	require.Error(t, gr2.NewLobbyCodec(gr2.Info, false).GameTransition(room, []gs.Value{gs.S(id)}),
		"rooms-disabled GR2 accepted the transition")
	hosted := *room
	hosted.Dedicated = false
	require.Error(t, c.GameTransition(&hosted, []gs.Value{gs.S(id)}), "hosted room accepted")
	require.ErrorIs(t, xiii.NewLobbyCodec(xiii.Info).GameTransition(room, []gs.Value{gs.S(id)}), game.ErrUnsupported,
		"XIII transition")
}

func TestNativeDescriptionLayoutClearsPasswordAndSetsRealEndpoint(t *testing.T) {
	source := make([]byte, 84)
	copy(source[16:32], "private-fixture!")
	encoded, err := gr2.GameDescription("192.0.2.1", 3659, source, "st01_map", "assault")
	require.NoError(t, err)
	require.Len(t, encoded, 84)
	require.Equal(t, make([]byte, 16), encoded[16:32], "password")
	require.Equal(t, []byte{192, 0, 2, 1}, encoded[76:80], "address")
	require.Equal(t, uint16(3659), binary.LittleEndian.Uint16(encoded[80:]), "port")
	require.Equal(t, uint32(0), u32(encoded, 72))
	require.Equal(t, uint32(1), u32(encoded, 44))
	require.Equal(t, byte('p'), source[16], "template modified")
	for _, bad := range []struct {
		address string
		port    int
		size    int
	}{{"0.0.0.0", 1, 84}, {"127.0.0.1", 1, 84}, {"224.0.0.1", 1, 84}, {"255.255.255.255", 1, 84},
		{"::1", 1, 84}, {"192.0.2.01", 1, 84}, {"192.0.2.1", 0, 84}, {"192.0.2.1", 65536, 84}, {"192.0.2.1", 1, 83}} {
		_, err := gr2.GameDescription(bad.address, bad.port, make([]byte, bad.size), "st01_map", "assault")
		require.Error(t, err, "%+v accepted", bad)
	}
}

func TestAllOriginalMapSelectorsEncodeWithoutChangingModeOrEndpoint(t *testing.T) {
	for index := range 10 {
		mode := "assault"
		if index == 9 {
			mode = "team-survival"
		}
		payload, err := gr2.GameDescription("192.0.2.1", 3659, make([]byte, 84), mapName(index), mode)
		require.NoError(t, err)
		wantMode := uint32(1)
		if index == 9 {
			wantMode = 4
		}
		require.Equal(t, uint32(index), u32(payload, 0x20), "map %d selector", index)
		require.Equal(t, wantMode, u32(payload, 0x2c), "map %d mode", index)
		require.Equal(t, []byte{192, 0, 2, 1}, payload[0x4c:0x50], "map %d address", index)
		require.Equal(t, make([]byte, 16), payload[0x10:0x20], "map %d password", index)
	}
	for _, invalid := range []string{"st00_map", "st11_map", "ST01_MAP", "st1_map", "other", ""} {
		_, err := gr2.GameDescription("192.0.2.1", 3659, make([]byte, 84), invalid, "assault")
		require.Error(t, err, "map %q accepted", invalid)
	}
}

func TestMapChangeRefreshesDescriptionInPlaceWithoutDroppingMembers(t *testing.T) {
	path := workerPath(t)
	writeRecord(t, path, workerRecord(100, nil))
	now := 100.0
	h := registry(t, path, &now)
	first := children(t, h)[0].Items
	roomID, _ := strconv.Atoi(first[2].Text)
	room := activeRoom(h, roomID)
	member := lobby.Member{IP: "192.0.2.2", User: "synthetic-member"}
	h.Locked(func() { room.Members[member] = struct{}{} })
	removed := removals(h)
	for index := range 10 {
		mode := "assault"
		if index == 9 {
			mode = "team-survival"
		}
		writeRecord(t, path, workerRecord(100, map[string]any{"map": mapName(index), "mode": mode}))
		refreshed := children(t, h)[0].Items
		require.Equal(t, first[2].Text, refreshed[2].Text, "room ID changed")
		require.Contains(t, room.Members, member, "member dropped")
		require.Equal(t, uint32(index), u32(room.Info, 0x20), "map %d selector", index)
		require.Equal(t, room.Info, room.AdditionalInfo, "map %d additional info", index)
	}
	require.Empty(t, *removed)
}

func TestSurvivalAdvertisementUsesRealModeAndPreservesUnprovedNeighbor(t *testing.T) {
	template := make([]byte, 84)
	binary.LittleEndian.PutUint32(template[0x30:], 7)
	encoded, err := gr2.GameDescription("192.0.2.1", 3659, template, "st01_map", "team-survival")
	require.NoError(t, err)
	require.Equal(t, uint32(4), u32(encoded, 0x2c), "mode")
	require.Equal(t, uint32(7), u32(encoded, 0x30), "neighbor")
	for _, unsupported := range []string{"sabotage", "no-rules", "4", "", "Assault"} {
		_, err := gr2.GameDescription("192.0.2.1", 3659, template, "st01_map", unsupported)
		require.Error(t, err, "mode %q accepted", unsupported)
	}
}

func TestOnslaughtAndSurvivalOnlySandboxFollowOriginalSelectors(t *testing.T) {
	template := make([]byte, 84)
	binary.LittleEndian.PutUint32(template[0x30:], 7)
	encoded, err := gr2.GameDescription("192.0.2.1", 3659, template, "st01_map", "onslaught")
	require.NoError(t, err)
	require.Equal(t, uint32(3), u32(encoded, 0x2c), "mode")
	require.Equal(t, uint32(7), u32(encoded, 0x30), "neighbor")
	for _, unsupported := range []string{"assault", "onslaught"} {
		_, err := gr2.GameDescription("192.0.2.1", 3659, template, "st10_map", unsupported)
		require.Error(t, err, "st10 %s accepted", unsupported)
	}
	path := workerPath(t)
	for _, mode := range []string{"assault", "onslaught"} {
		writeRecord(t, path, workerRecord(100, map[string]any{"map": "st10_map", "mode": mode}))
		require.Nil(t, gr2.ReadWorker(path, gr2.Info, at(100)), "st10 %s advertised", mode)
	}
	writeRecord(t, path, workerRecord(100, map[string]any{"map": "st10_map", "mode": "team-survival"}))
	require.NotNil(t, gr2.ReadWorker(path, gr2.Info, at(100)), "st10 survival not advertised")
}

func TestModeChangeUpdatesNameAndEnumWithoutDroppingDirectoryMembers(t *testing.T) {
	path := workerPath(t)
	writeRecord(t, path, workerRecord(100, nil))
	now := 100.0
	h := registry(t, path, &now)
	first := children(t, h)[0].Items
	roomID, _ := strconv.Atoi(first[2].Text)
	room := activeRoom(h, roomID)
	member := lobby.Member{IP: "192.0.2.2", User: "synthetic-member"}
	h.Locked(func() { room.Members[member] = struct{}{} })
	for _, c := range []struct {
		mode, name string
		enum       uint32
	}{{"team-survival", "Tubisoft GR2 Team Survival", 4}, {"onslaught", "Tubisoft GR2 Onslaught", 3}} {
		writeRecord(t, path, workerRecord(100, map[string]any{"mode": c.mode}))
		updated := children(t, h)[0].Items
		require.Equal(t, first[2].Text, updated[2].Text, "%s: room ID", c.mode)
		titletest.RequireValue(t, gs.S(c.name), updated[1], "%s: listed name", c.mode)
		require.Equal(t, c.name, room.Name, "%s: room name", c.mode)
		require.Equal(t, c.enum, u32(room.Info, 0x2c), "%s: mode enum", c.mode)
		require.Contains(t, room.Members, member, "member dropped")
	}
	writeRecord(t, path, workerRecord(100, map[string]any{"mode": "sabotage"}))
	require.Empty(t, children(t, h), "sabotage advertised")
}

func TestStaleStoppedAndInvalidWorkersAreAbsent(t *testing.T) {
	path := workerPath(t)
	for _, changes := range []map[string]any{
		{"updated": 94}, {"updated": 100.5}, {"updated": "100"}, {"updated": true}, {"ready": false}, {"ready": 1},
		{"description": "00"}, {"description": hexZeros(84) + "0"}, {"description": 0}, {"map": "other"},
		{"mode": "sabotage"}, {"players": 9}, {"players": -1}, {"players": json.Number("1.0")}, {"capacity": 0}, {"capacity": 17},
		{"port": 0}, {"port": 65536}, {"port": "3659"}, {"port": json.Number("3659.0")}, {"port": json.Number("3.659e3")}, {"run_id": "bad"}, {"run_id": "A" + hexZeros(31)},
		{"address": "0.0.0.0"}, {"address": "127.0.0.1"}, {"address": "192.0.2.256"}, {"address": "::1"},
		{"address": true}, {"schema": "other"}, {"run_id": nil},
	} {
		writeRecord(t, path, workerRecord(100, changes))
		require.Nil(t, gr2.ReadWorker(path, gr2.Info, at(100)), "%v advertised", changes)
	}
	for _, raw := range []string{`[]`, `null`, `{"schema":`, string(make([]byte, 4097))} {
		require.NoError(t, os.WriteFile(path, []byte(raw), 0o600))
		require.Nil(t, gr2.ReadWorker(path, gr2.Info, at(100)), "%.20q advertised", raw)
	}
	writeRecord(t, path, workerRecord(100, nil))
	require.NotNil(t, gr2.ReadWorker(path, gr2.Info, at(101)), "fresh worker absent")
	require.NotNil(t, gr2.ReadWorker(path, gr2.Info, at(105)), "fresh worker absent")
	link := filepath.Join(t.TempDir(), "link.json")
	require.NoError(t, os.Symlink(path, link))
	require.Nil(t, gr2.ReadWorker(link, gr2.Info, at(100)), "symlinked state advertised")
	require.NoError(t, os.Remove(path))
	require.Nil(t, gr2.ReadWorker(path, gr2.Info, at(100)), "missing state advertised")
}

func TestWorkerSpecAndPythonForms(t *testing.T) {
	path := workerPath(t)
	// bytes.fromhex accepts whitespace between pairs; IPv4Address accepts an integer.
	writeRecord(t, path, workerRecord(100.25, map[string]any{"description": " " + hexZeros(42) + "\n" + hexZeros(42) + " ",
		"address": 3221225985, "capacity": 16, "players": 16, "mode": "onslaught", "updated": 99.5}))
	worker := gr2.ReadWorker(path, gr2.Info, at(100))
	require.NotNil(t, worker, "worker absent")
	info, err := gr2.GameDescription("192.0.2.1", 3659, make([]byte, 84), "st01_map", "onslaught")
	require.NoError(t, err)
	want := lobby.RoomSpec{Name: "Tubisoft GR2 Onslaught", Product: "GHOSTRECON2PS2", GroupType: "6", ParentID: "1",
		Flags: "8", MaxPlayers: "16", MaxSpectators: "0", Info: info, AdditionalInfo: info, GamePort: "3659",
		GameVersion: "1.0", SDKVersion: "GR2PS21.0", LocalIP: "192.0.2.1"}
	require.True(t, worker.Spec.Equal(want), "spec %+v, want %+v", worker.Spec, want)
	require.Equal(t, "192.0.2.1", worker.Address)
	require.Equal(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", worker.RunID)
	require.Equal(t, 16, worker.Players)
	for _, bad := range []string{"0 0" + hexZeros(83), hexZeros(83) + "0g"} {
		writeRecord(t, path, workerRecord(100, map[string]any{"description": bad}))
		require.Nil(t, gr2.ReadWorker(path, gr2.Info, at(100)), "description %q accepted", bad)
	}
}

func TestNativeCountsWorkerRestartsAndExpiryRemoveRooms(t *testing.T) {
	path := workerPath(t)
	writeRecord(t, path, workerRecord(100, nil))
	now := 100.0
	h := registry(t, path, &now)
	removed := removals(h)
	first := children(t, h)[0].Items
	require.Len(t, first, 20, "record %s", servicetest.Show(first))
	titletest.RequireValues(t, strs("8", "0"), first[12:14], "players")
	firstID, _ := strconv.Atoi(first[2].Text)
	room := activeRoom(h, firstID)
	h.Locked(func() {
		room.Members[lobby.Member{IP: "192.0.2.2", User: "fixture"}] = struct{}{}
		fields, err := h.Title.Lobby.GroupFields(room)
		require.NoError(t, err)
		titletest.RequireValue(t, gs.S("0"), fields[13], "group fields %s", servicetest.Show(fields))
		require.False(t, h.Title.Lobby.BindHost(room, room.Owner, room.PeerIP, struct{}{}), "worker room bound a host")
	})
	writeRecord(t, path, workerRecord(100, map[string]any{"players": 1}))
	titletest.RequireValue(t, gs.S("1"), children(t, h)[0].Items[13], "players")
	writeRecord(t, path, workerRecord(100, map[string]any{"address": "192.0.2.3", "port": 3660, "capacity": 16}))
	activeRoom(h, 0) // any lookup synchronizes the worker
	require.Equal(t, "192.0.2.3", room.PeerIP)
	require.Equal(t, "3660", room.GamePort)
	require.Equal(t, "16", room.MaxPlayers)
	writeRecord(t, path, workerRecord(100, map[string]any{"run_id": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}))
	second := children(t, h)[0].Items
	secondID, _ := strconv.Atoi(second[2].Text)
	require.NotEqual(t, firstID, secondID, "restart kept the room ID")
	require.Equal(t, []int{firstID}, *removed, "restart removals")
	h.Locked(func() { now = 106 })
	require.Empty(t, children(t, h), "expiry")
	require.Equal(t, []int{firstID, secondID}, *removed, "expiry removals")
}

// poll runs PollDedicated until the test ends.
func poll(t *testing.T, h *titletest.Harness, interval time.Duration) <-chan struct{} {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		h.Title.Lobby.PollDedicated(ctx, interval)
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done })
	return done
}

func TestPollingRemovesAnExpiredRoom(t *testing.T) {
	path := workerPath(t)
	writeRecord(t, path, workerRecord(100, nil))
	now := 100.0
	h := registry(t, path, &now)
	removed := make(chan int, 1)
	h.Locked(func() {
		service.Subscribe(h.RT, lobby.RoomRemoved, func(r *lobby.Room) { removed <- r.ID })
	})
	poll(t, h, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		var list []gs.Value
		var err error
		h.Locked(func() { list, err = h.Title.Lobby.Children("") })
		return err == nil && len(list) == 1
	}, 3*time.Second, 5*time.Millisecond, "worker room never appeared")
	// The file stays; only the poller sees the record age past MaxWorkerAge.
	h.Locked(func() { now += gr2.MaxWorkerAge.Seconds() + 1 })
	select {
	case <-removed:
	case <-time.After(3 * time.Second):
		require.Fail(t, "poller did not remove the room")
	}

	// Without a worker directory there is nothing to poll.
	finished := poll(t, titletest.New(t, gr2.Definition(), nil), time.Millisecond)
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		require.Fail(t, "PollDedicated ran without a worker directory")
	}
}

func TestGameListingJoinEndpointAndExpiryRetainGSSession(t *testing.T) {
	path := workerPath(t)
	writeRecord(t, path, workerRecord(100, nil))
	now := 100.0
	h := registry(t, path, &now)
	product := gr2.Info.Product
	client := h.PlainLobbyLogin("192.0.2.50", "Fixture", strs("1", "1.0", "", "0")...)
	client.Send(0xd1, gs.S("23"), gs.L(strs("1", "", "0")...))
	client.Expect(0xd1, gs.S("38"), gs.L(gs.S("23"), gs.L(strs("1", "")...)))
	_, fields := client.Receive()
	listing := fields[1].Items[3].Items
	require.Len(t, listing, 1, "listing %s", servicetest.Show(listing))
	roomID := listing[0].Items[2].Text
	join := func(c *servicetest.Client, id string) {
		t.Helper()
		c.Send(0xd1, gs.S("24"), gs.L(strs(id, "", "0", "0", product)...))
		c.Expect(0xd1, gs.S("38"), gs.L(gs.S("24"), gs.L(strs(id, "")...)))
		_, fields := c.Receive()
		titletest.RequireValue(t, gs.S("53"), fields[0], "join record %s", servicetest.Show(fields))
	}
	join(client, roomID)
	client.Send(0xd1, gs.S("42"), gs.L(gs.B(make([]byte, 28))))
	client.Expect(0xd1, gs.S("38"), gs.L(gs.S("42")))
	client.Expect(0xd1, gs.S("56"), gs.L(gs.S(roomID), gs.B(nil), gs.S("3659"), gs.S("192.0.2.1"), gs.S("192.0.2.1")))
	// The retail client reports operation 34 immediately after the endpoint
	// handoff; its SDK consumes no separate reply.
	report := func(c *servicetest.Client, id string, subtypes ...string) {
		t.Helper()
		for _, subtype := range subtypes {
			c.Send(0xd1, gs.S(subtype), gs.L(gs.S(id)))
		}
		c.SendEmpty(0x3a)
		c.Expect(0x3a)
	}
	report(client, roomID, "34")
	id, _ := strconv.Atoi(roomID)
	members := func(id int) int {
		n := -1
		h.Locked(func() {
			if room := h.Title.Lobby.ActiveRoom(id); room != nil {
				n = len(room.Members)
			}
		})
		return n
	}
	// Both retail clients sent operation 70 at the same round boundary. It
	// formerly fell through and closed GS sockets.
	other := h.PlainLobbyLogin("192.0.2.51", "OtherFixture", strs("1", "1.0", "", "0")...)
	other.Send(0xd1, gs.S("24"), gs.L(strs(roomID, "", "0", "0", product)...))
	other.Receive()
	other.Receive()
	require.Equal(t, 2, members(id), "members")
	room := activeRoom(h, id)
	for range 2 {
		for _, joined := range []*servicetest.Client{client, other} {
			// No fabricated operation-70 ACK precedes the heartbeat, and
			// neither connection reaches EOF.
			report(joined, roomID, "70")
		}
		require.Equal(t, 2, members(id), "members")
		require.Same(t, room, activeRoom(h, id), "same room")
	}
	client.Send(0xd1, gs.S("8"), gs.L(gs.S(roomID)))
	client.Expect(0xd1, gs.S("38"), gs.L(gs.S("8"), gs.L(gs.S(roomID))))
	require.Equal(t, 1, members(id), "members after leaving")
	report(client, roomID, "34", "70")
	client.Send(0xd1, gs.S("24"), gs.L(strs(roomID, "", "0", "0", product)...))
	client.Receive()
	client.Receive()
	require.Equal(t, 2, members(id), "members after rejoining")
	other.Close()

	require.NoError(t, os.Remove(path))
	activeRoom(h, 0) // as polling would
	client.Expect(0xd1, gs.S("55"), gs.L(gs.S(roomID)))
	// A worker expiry/restart can race the client's last one-way game/round
	// report. It must not force a new account sign-in.
	report(client, roomID, "34", "70")
	writeRecord(t, path, workerRecord(100, map[string]any{"run_id": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}))
	var newID string
	if list := children(t, h); len(list) == 1 {
		newID = list[0].Items[2].Text
	}
	require.NotEmpty(t, newID, "new room")
	require.NotEqual(t, roomID, newID, "new room")
	join(client, newID)
	// A delayed old report also cannot invalidate a newly joined room on this
	// same authenticated GS connection.
	report(client, roomID, "34", "70")
	nid, _ := strconv.Atoi(newID)
	require.Equal(t, 1, members(nid), "members in the new room")
	// No background watcher here: this incoming report discovers expiry
	// itself and invokes removal during the room lookup.
	require.NoError(t, os.Remove(path))
	client.Send(0xd1, gs.S("34"), gs.L(gs.S(newID)))
	client.SendEmpty(0x3a)
	client.Expect(0xd1, gs.S("55"), gs.L(gs.S(newID)))
	client.Expect(0x3a)
}
