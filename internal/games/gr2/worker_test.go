package gr2_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/gr2"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/xiii"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title/titletest"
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
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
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
		if list, err = h.Title.Lobby.Children(""); err != nil {
			t.Fatal(err)
		}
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

func TestRoundReportIsScopedToGR2AndTheJoinedDedicatedRoom(t *testing.T) {
	path := workerPath(t)
	writeRecord(t, path, workerRecord(100, nil))
	now := 100.0
	h := registry(t, path, &now)
	roomID, _ := strconv.Atoi(children(t, h)[0].Items[2].Text)
	room := activeRoom(h, roomID)
	id := strconv.Itoa(roomID)
	c := roomsCodec()
	if err := c.GameTransition(room, []gs.Value{gs.S(id)}); err != nil {
		t.Fatal(err)
	}
	for _, fields := range [][]gs.Value{nil, {gs.S("1")}, {gs.L(gs.S(id))}, {gs.S(id), gs.S("extra")}, {gs.B([]byte("1000"))}} {
		if err := c.GameTransition(room, fields); err == nil {
			t.Fatalf("fields %s accepted", show(fields))
		}
	}
	if err := gr2.NewLobbyCodec(gr2.Info, false).GameTransition(room, []gs.Value{gs.S(id)}); err == nil {
		t.Fatal("rooms-disabled GR2 accepted the transition")
	}
	hosted := *room
	hosted.Dedicated = false
	if err := c.GameTransition(&hosted, []gs.Value{gs.S(id)}); err == nil {
		t.Fatal("hosted room accepted")
	}
	if err := xiii.NewLobbyCodec(xiii.Info).GameTransition(room, []gs.Value{gs.S(id)}); !errors.Is(err, game.ErrUnsupported) {
		t.Fatalf("XIII transition: %v", err)
	}
}

func TestNativeDescriptionLayoutClearsPasswordAndSetsRealEndpoint(t *testing.T) {
	source := make([]byte, 84)
	copy(source[16:32], "private-fixture!")
	encoded, err := gr2.GameDescription("192.0.2.1", 3659, source, "st01_map", "assault")
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) != 84 || !slices.Equal(encoded[16:32], make([]byte, 16)) ||
		!slices.Equal(encoded[76:80], []byte{192, 0, 2, 1}) || binary.LittleEndian.Uint16(encoded[80:]) != 3659 ||
		u32(encoded, 72) != 0 || u32(encoded, 44) != 1 {
		t.Fatalf("description % x", encoded)
	}
	if source[16] != 'p' {
		t.Fatal("template modified")
	}
	for _, bad := range []struct {
		address string
		port    int
		size    int
	}{{"0.0.0.0", 1, 84}, {"127.0.0.1", 1, 84}, {"224.0.0.1", 1, 84}, {"255.255.255.255", 1, 84},
		{"::1", 1, 84}, {"192.0.2.01", 1, 84}, {"192.0.2.1", 0, 84}, {"192.0.2.1", 65536, 84}, {"192.0.2.1", 1, 83}} {
		if _, err := gr2.GameDescription(bad.address, bad.port, make([]byte, bad.size), "st01_map", "assault"); err == nil {
			t.Fatalf("%+v accepted", bad)
		}
	}
}

func TestAllOriginalMapSelectorsEncodeWithoutChangingModeOrEndpoint(t *testing.T) {
	for index := range 10 {
		mode := "assault"
		if index == 9 {
			mode = "team-survival"
		}
		payload, err := gr2.GameDescription("192.0.2.1", 3659, make([]byte, 84), gr2.MapIDs[index], mode)
		if err != nil {
			t.Fatal(err)
		}
		wantMode := uint32(1)
		if index == 9 {
			wantMode = 4
		}
		if u32(payload, 0x20) != uint32(index) || u32(payload, 0x2c) != wantMode ||
			!slices.Equal(payload[0x4c:0x50], []byte{192, 0, 2, 1}) || !slices.Equal(payload[0x10:0x20], make([]byte, 16)) {
			t.Fatalf("map %d: % x", index, payload)
		}
	}
	for _, invalid := range []string{"st00_map", "st11_map", "ST01_MAP", "st1_map", "other", ""} {
		if _, err := gr2.GameDescription("192.0.2.1", 3659, make([]byte, 84), invalid, "assault"); err == nil {
			t.Fatalf("map %q accepted", invalid)
		}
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
		writeRecord(t, path, workerRecord(100, map[string]any{"map": gr2.MapIDs[index], "mode": mode}))
		refreshed := children(t, h)[0].Items
		if refreshed[2].Text != first[2].Text {
			t.Fatalf("room ID changed: %s", refreshed[2].Text)
		}
		if _, ok := room.Members[member]; !ok {
			t.Fatal("member dropped")
		}
		if u32(room.Info, 0x20) != uint32(index) || !slices.Equal(room.Info, room.AdditionalInfo) {
			t.Fatalf("map %d: info % x", index, room.Info)
		}
	}
	if len(*removed) != 0 {
		t.Fatalf("removed %v", *removed)
	}
}

func TestSurvivalAdvertisementUsesRealModeAndPreservesUnprovedNeighbor(t *testing.T) {
	template := make([]byte, 84)
	binary.LittleEndian.PutUint32(template[0x30:], 7)
	encoded, err := gr2.GameDescription("192.0.2.1", 3659, template, "st01_map", "team-survival")
	if err != nil {
		t.Fatal(err)
	}
	if u32(encoded, 0x2c) != 4 || u32(encoded, 0x30) != 7 {
		t.Fatalf("% x", encoded)
	}
	for _, unsupported := range []string{"sabotage", "no-rules", "4", "", "Assault"} {
		if _, err := gr2.GameDescription("192.0.2.1", 3659, template, "st01_map", unsupported); err == nil {
			t.Fatalf("mode %q accepted", unsupported)
		}
	}
}

func TestOnslaughtAndSurvivalOnlySandboxFollowOriginalSelectors(t *testing.T) {
	template := make([]byte, 84)
	binary.LittleEndian.PutUint32(template[0x30:], 7)
	encoded, err := gr2.GameDescription("192.0.2.1", 3659, template, "st01_map", "onslaught")
	if err != nil {
		t.Fatal(err)
	}
	if u32(encoded, 0x2c) != 3 || u32(encoded, 0x30) != 7 {
		t.Fatalf("% x", encoded)
	}
	for _, unsupported := range []string{"assault", "onslaught"} {
		if _, err := gr2.GameDescription("192.0.2.1", 3659, template, "st10_map", unsupported); err == nil {
			t.Fatalf("st10 %s accepted", unsupported)
		}
	}
	path := workerPath(t)
	for _, mode := range []string{"assault", "onslaught"} {
		writeRecord(t, path, workerRecord(100, map[string]any{"map": "st10_map", "mode": mode}))
		if gr2.ReadWorker(path, gr2.Info, at(100)) != nil {
			t.Fatalf("st10 %s advertised", mode)
		}
	}
	writeRecord(t, path, workerRecord(100, map[string]any{"map": "st10_map", "mode": "team-survival"}))
	if gr2.ReadWorker(path, gr2.Info, at(100)) == nil {
		t.Fatal("st10 survival not advertised")
	}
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
		if updated[2].Text != first[2].Text || !updated[1].Is(c.name) || room.Name != c.name || u32(room.Info, 0x2c) != c.enum {
			t.Fatalf("%s: %s", c.mode, show(updated))
		}
		if _, ok := room.Members[member]; !ok {
			t.Fatal("member dropped")
		}
	}
	writeRecord(t, path, workerRecord(100, map[string]any{"mode": "sabotage"}))
	if list := children(t, h); len(list) != 0 {
		t.Fatalf("sabotage advertised: %s", show(list))
	}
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
		if gr2.ReadWorker(path, gr2.Info, at(100)) != nil {
			t.Fatalf("%v advertised", changes)
		}
	}
	for _, raw := range []string{`[]`, `null`, `{"schema":`, string(make([]byte, 4097))} {
		os.WriteFile(path, []byte(raw), 0o600)
		if gr2.ReadWorker(path, gr2.Info, at(100)) != nil {
			t.Fatalf("%.20q advertised", raw)
		}
	}
	writeRecord(t, path, workerRecord(100, nil))
	if gr2.ReadWorker(path, gr2.Info, at(101)) == nil || gr2.ReadWorker(path, gr2.Info, at(105)) == nil {
		t.Fatal("fresh worker absent")
	}
	link := filepath.Join(t.TempDir(), "link.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if gr2.ReadWorker(link, gr2.Info, at(100)) != nil {
		t.Fatal("symlinked state advertised")
	}
	os.Remove(path)
	if gr2.ReadWorker(path, gr2.Info, at(100)) != nil {
		t.Fatal("missing state advertised")
	}
}

func TestWorkerSpecAndPythonForms(t *testing.T) {
	path := workerPath(t)
	// bytes.fromhex accepts whitespace between pairs; IPv4Address accepts an integer.
	writeRecord(t, path, workerRecord(100.25, map[string]any{"description": " " + hexZeros(42) + "\n" + hexZeros(42) + " ",
		"address": 3221225985, "capacity": 16, "players": 16, "mode": "onslaught", "updated": 99.5}))
	worker := gr2.ReadWorker(path, gr2.Info, at(100))
	if worker == nil {
		t.Fatal("worker absent")
	}
	info, _ := gr2.GameDescription("192.0.2.1", 3659, make([]byte, 84), "st01_map", "onslaught")
	want := lobby.RoomSpec{Name: "Tubisoft GR2 Onslaught", Product: "GHOSTRECON2PS2", GroupType: "6", ParentID: "1",
		Flags: "8", MaxPlayers: "16", MaxSpectators: "0", Info: info, AdditionalInfo: info, GamePort: "3659",
		GameVersion: "1.0", SDKVersion: "GR2PS21.0", LocalIP: "192.0.2.1"}
	if !worker.Spec.Equal(want) || worker.Address != "192.0.2.1" || worker.RunID != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" ||
		worker.Players != 16 {
		t.Fatalf("worker %+v", worker)
	}
	for _, bad := range []string{"0 0" + hexZeros(83), hexZeros(83) + "0g"} {
		writeRecord(t, path, workerRecord(100, map[string]any{"description": bad}))
		if gr2.ReadWorker(path, gr2.Info, at(100)) != nil {
			t.Fatalf("description %q accepted", bad)
		}
	}
}

func TestNativeCountsWorkerRestartsAndExpiryRemoveRooms(t *testing.T) {
	path := workerPath(t)
	writeRecord(t, path, workerRecord(100, nil))
	now := 100.0
	h := registry(t, path, &now)
	removed := removals(h)
	first := children(t, h)[0].Items
	if len(first) != 20 || !gs.EqualValues(first[12:14], strs("8", "0")) {
		t.Fatalf("record %s", show(first))
	}
	firstID, _ := strconv.Atoi(first[2].Text)
	room := activeRoom(h, firstID)
	h.Locked(func() {
		room.Members[lobby.Member{IP: "192.0.2.2", User: "fixture"}] = struct{}{}
		fields, err := h.Title.Lobby.GroupFields(room)
		if err != nil || !fields[13].Is("0") {
			t.Fatalf("group fields %s %v", show(fields), err)
		}
		if h.Title.Lobby.BindHost(room, room.Owner, room.PeerIP, struct{}{}) {
			t.Fatal("worker room bound a host")
		}
	})
	writeRecord(t, path, workerRecord(100, map[string]any{"players": 1}))
	if got := children(t, h)[0].Items[13]; !got.Is("1") {
		t.Fatalf("players %s", show([]gs.Value{got}))
	}
	writeRecord(t, path, workerRecord(100, map[string]any{"address": "192.0.2.3", "port": 3660, "capacity": 16}))
	activeRoom(h, 0) // any lookup synchronizes the worker
	if room.PeerIP != "192.0.2.3" || room.GamePort != "3660" || room.MaxPlayers != "16" {
		t.Fatalf("room %s %s %s", room.PeerIP, room.GamePort, room.MaxPlayers)
	}
	writeRecord(t, path, workerRecord(100, map[string]any{"run_id": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}))
	second := children(t, h)[0].Items
	secondID, _ := strconv.Atoi(second[2].Text)
	if secondID == firstID || !slices.Equal(*removed, []int{firstID}) {
		t.Fatalf("restart: %d %v", secondID, *removed)
	}
	h.Locked(func() { now = 106 })
	if list := children(t, h); len(list) != 0 || !slices.Equal(*removed, []int{firstID, secondID}) {
		t.Fatalf("expiry: %s %v", show(list), *removed)
	}
}

func TestPollingRemovesAnExpiredRoom(t *testing.T) {
	path := workerPath(t)
	writeRecord(t, path, workerRecord(float64(time.Now().UnixNano())/1e9, nil))
	h := newHarness(t, path)
	removed := make(chan int, 1)
	h.Locked(func() {
		service.Subscribe(h.RT, lobby.RoomRemoved, func(r *lobby.Room) { removed <- r.ID })
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		h.Title.Lobby.PollDedicated(ctx, 10*time.Millisecond)
		close(done)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for len(children(t, h)) != 1 {
		if time.Now().After(deadline) {
			t.Fatal("worker room never appeared")
		}
		time.Sleep(5 * time.Millisecond)
	}
	os.Remove(path)
	select {
	case <-removed:
	case <-time.After(3 * time.Second):
		t.Fatal("poller did not remove the room")
	}
	cancel()
	<-done

	// Without a worker directory there is nothing to poll.
	plain := titletest.New(t, gr2.Definition(), nil)
	finished := make(chan struct{})
	go func() {
		plain.Title.Lobby.PollDedicated(context.Background(), time.Millisecond)
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("PollDedicated ran without a worker directory")
	}
}

func TestGameListingJoinEndpointAndExpiryRetainGSSession(t *testing.T) {
	path := workerPath(t)
	wall := func() float64 { return float64(time.Now().UnixNano()) / 1e9 }
	writeRecord(t, path, workerRecord(wall(), nil))
	h := newHarness(t, path)
	product := gr2.Info.Product
	client := h.PlainLobbyLogin("192.0.2.50", "Fixture", strs("1", "1.0", "", "0")...)
	client.Send(0xd1, gs.S("23"), gs.L(strs("1", "", "0")...))
	client.Expect(0xd1, gs.S("38"), gs.L(gs.S("23"), gs.L(strs("1", "")...)))
	_, fields := client.Receive()
	listing := fields[1].Items[3].Items
	if len(listing) != 1 {
		t.Fatalf("listing %s", show(listing))
	}
	roomID := listing[0].Items[2].Text
	join := func(c *servicetest.Client, id string) {
		t.Helper()
		c.Send(0xd1, gs.S("24"), gs.L(strs(id, "", "0", "0", product)...))
		c.Expect(0xd1, gs.S("38"), gs.L(gs.S("24"), gs.L(strs(id, "")...)))
		if _, fields := c.Receive(); !fields[0].Is("53") {
			t.Fatalf("join record %s", show(fields))
		}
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
	if n := members(id); n != 2 {
		t.Fatalf("%d members", n)
	}
	room := activeRoom(h, id)
	for range 2 {
		for _, joined := range []*servicetest.Client{client, other} {
			// No fabricated operation-70 ACK precedes the heartbeat, and
			// neither connection reaches EOF.
			report(joined, roomID, "70")
		}
		if n := members(id); n != 2 || activeRoom(h, id) != room {
			t.Fatalf("%d members, same room %v", n, activeRoom(h, id) == room)
		}
	}
	client.Send(0xd1, gs.S("8"), gs.L(gs.S(roomID)))
	client.Expect(0xd1, gs.S("38"), gs.L(gs.S("8"), gs.L(gs.S(roomID))))
	if n := members(id); n != 1 {
		t.Fatalf("%d members after leaving", n)
	}
	report(client, roomID, "34", "70")
	client.Send(0xd1, gs.S("24"), gs.L(strs(roomID, "", "0", "0", product)...))
	client.Receive()
	client.Receive()
	if n := members(id); n != 2 {
		t.Fatalf("%d members after rejoining", n)
	}
	other.Close()

	os.Remove(path)
	activeRoom(h, 0) // as polling would
	client.Expect(0xd1, gs.S("55"), gs.L(gs.S(roomID)))
	// A worker expiry/restart can race the client's last one-way game/round
	// report. It must not force a new account sign-in.
	report(client, roomID, "34", "70")
	writeRecord(t, path, workerRecord(wall(), map[string]any{"run_id": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}))
	var newID string
	if list := children(t, h); len(list) == 1 {
		newID = list[0].Items[2].Text
	}
	if newID == "" || newID == roomID {
		t.Fatalf("new room %q", newID)
	}
	join(client, newID)
	// A delayed old report also cannot invalidate a newly joined room on this
	// same authenticated GS connection.
	report(client, roomID, "34", "70")
	nid, _ := strconv.Atoi(newID)
	if n := members(nid); n != 1 {
		t.Fatalf("%d members in the new room", n)
	}
	// No background watcher here: this incoming report discovers expiry
	// itself and invokes removal during the room lookup.
	os.Remove(path)
	client.Send(0xd1, gs.S("34"), gs.L(gs.S(newID)))
	client.SendEmpty(0x3a)
	client.Expect(0xd1, gs.S("55"), gs.L(gs.S(newID)))
	client.Expect(0x3a)
}
