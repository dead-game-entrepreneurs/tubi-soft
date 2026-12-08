package gr2

// Ports of the GR2 cases in ProfileTests (tests/test_games.py).

import (
	"errors"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/rooms"
)

const xiiiProduct = "XIIIPS2US"

func TestGR2UsesItsNativeINIDialect(t *testing.T) {
	body := New(Info).Bootstrap("192.0.2.1", 30010, 30011, "192.0.2.1", 30012, 0)
	want := "[Servers]\r\nRouterIP0=192.0.2.1\r\nRouterPort0=30010\r\n" +
		"RouterLauncherPort0=30011\r\nNATServerIP0=192.0.2.1\r\nNATServerPort0=30012\r\n"
	if string(body) != want || len(body) >= 1460 {
		t.Fatalf("bootstrap %q", body)
	}
}

func TestGR2DoesNotInheritXIIIRoomSchemas(t *testing.T) {
	p := New(Info)
	r := rooms.NewRegistry(func() time.Time { return time.Unix(1_000_000, 0) })
	fields := []gs.Value{gs.S("12"), gs.S("1"), gs.L(
		gs.S("launcher"), gs.S("1"), gs.S("Same name"), gs.S(Info.Product), gs.S("6"), gs.S("16"), gs.S("0"),
		gs.B([]byte("opaque")), gs.B([]byte{0}), gs.S(""), gs.S("1.0"), gs.S("fixture-sdk"), gs.S("8208"),
		gs.S("192.0.2.2"), gs.S("7777"), gs.B(nil))}
	if _, err := r.Register("shared", "192.0.2.2", fields, p); !errors.Is(err, game.ErrUnsupported) {
		t.Fatalf("register: %v", err)
	}
	if _, err := p.LauncherGroups(); !errors.Is(err, game.ErrUnsupported) {
		t.Fatalf("launcher groups: %v", err)
	}
	if children, err := r.Children(Info.Product, ""); err != nil || len(children) != 0 {
		t.Fatalf("children %v %v", children, err)
	}
}

func TestGR2DiscoveryUsesItsOwnProductAndFourteenFieldFolder(t *testing.T) {
	p := New(Info)
	if err := p.DiscoveryLogin(game.Strs("GHOSTRECON2PS2")); err != nil {
		t.Fatal(err)
	}
	for _, fields := range [][]gs.Value{nil, game.Strs(xiiiProduct), game.Strs(Info.Product, "extra")} {
		if err := p.DiscoveryLogin(fields); err == nil {
			t.Fatalf("discovery accepted %v", fields)
		}
	}
	parent, err := p.ParentLobby(0)
	if err != nil {
		t.Fatal(err)
	}
	want := append(game.Strs("0", "Ghost Recon 2", "1", "1", "0", "0", "1", "", "", "GHOSTRECON2PS2"),
		gs.B(nil), gs.S("0"), gs.S("8"), gs.S("0"))
	if !gs.EqualValues(parent, want) {
		t.Fatalf("parent %v", parent)
	}
}

func TestGR2LoginNoticesUseTheNativeLanguageAndTwoStringRecord(t *testing.T) {
	p := New(Info)
	for _, language := range []string{"en", "de", "fr", "es", "it"} {
		notices, err := p.LoginNotices(game.Strs(language))
		if err != nil || !game.StringsEqual(notices, "", "") {
			t.Fatalf("%s: %v %v", language, notices, err)
		}
	}
	for _, fields := range [][]gs.Value{nil, game.Strs("en", "extra"), {gs.B([]byte("en"))},
		{gs.L(gs.S("en"))}, game.Strs("unknown")} {
		if _, err := p.LoginNotices(fields); err == nil {
			t.Fatalf("notices for %v", fields)
		}
	}
}

func TestGR2ParentJoinIsIndependentOfGameRoomsAndValidatesItsFields(t *testing.T) {
	p := New(Info)
	if p.Info().SupportsRooms {
		t.Fatal("GR2 supports rooms by default")
	}
	for _, option := range []string{"0", "1", "256", "4294967295"} {
		result, err := p.JoinParentLobby(game.Strs("1", "", option))
		if err != nil || !game.StringsEqual(result, "1", "") {
			t.Fatalf("option %s: %v %v", option, result, err)
		}
	}
	for _, fields := range [][]gs.Value{nil, game.Strs("1", ""), game.Strs("1000", "", "0"),
		game.Strs("1", "password", "0"), {gs.S("1"), gs.S(""), gs.B([]byte("0"))}, game.Strs("1", "", "-1")} {
		if _, err := p.JoinParentLobby(fields); err == nil {
			t.Fatalf("join accepted %v", fields)
		}
	}
}

func TestGR2ParentPlayerDataMatchesItsFixedNativeRecordSize(t *testing.T) {
	p := New(Info)
	record := make([]byte, 28)
	for i := range record {
		record[i] = byte(i)
	}
	if got, err := p.ParentPlayerInfo([]gs.Value{gs.B(record)}); err != nil || string(got) != string(record) {
		t.Fatalf("record %v %v", got, err)
	}
	for _, fields := range [][]gs.Value{nil, {gs.B(record), gs.B(record)}, game.Strs("text"),
		{gs.B(make([]byte, 27))}, {gs.B(make([]byte, 29))}} {
		if _, err := p.ParentPlayerInfo(fields); err == nil {
			t.Fatalf("record accepted %v", fields)
		}
	}
}
