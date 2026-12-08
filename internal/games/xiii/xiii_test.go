package xiii

// Ports of the XIII cases in ProfileTests (tests/test_games.py).

import (
	"errors"
	"testing"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
)

func TestXIIIWireFormatIsPreserved(t *testing.T) {
	got := string(New(Info).Bootstrap("192.0.2.1", 30000, 30001, "192.0.2.1", 30002, 0))
	want := "routerip0=192.0.2.1\r\nrouterport0=30000\r\nrouterlauncherport0=30001\r\n" +
		"natserverip0=192.0.2.1\r\nnatserverport0=30002\r\n"
	if got != want {
		t.Fatalf("bootstrap %q", got)
	}
}

func TestXIIIHasNoGR2LobbyHooks(t *testing.T) {
	p := New(Info)
	if _, err := p.LoginNotices(game.Strs("en")); !errors.Is(err, game.ErrUnsupported) {
		t.Fatalf("login notices: %v", err)
	}
	if _, err := p.JoinParentLobby(game.Strs("1", "", "0")); !errors.Is(err, game.ErrUnsupported) {
		t.Fatalf("parent join: %v", err)
	}
	record := make([]byte, 28)
	for i := range record {
		record[i] = byte(i)
	}
	if _, err := p.ParentPlayerInfo([]gs.Value{gs.B(record)}); !errors.Is(err, game.ErrUnsupported) {
		t.Fatalf("parent player data: %v", err)
	}
}
