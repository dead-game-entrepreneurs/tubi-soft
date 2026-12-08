package gsconnect

// Ports of the per-title bootstrap cases (XIII, 187 Ride or Die, Earned in
// Blood, GR2/R6/BiA) from tests/test_games.py and the title profile tests.

import (
	"testing"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
)

var sectioned = []string{"RouterIP0", "RouterPort0", "RouterLauncherPort0", "NATServerIP0", "NATServerPort0"}

func TestBodyDefaultKeysWithoutSection(t *testing.T) {
	info := &game.Info{Slug: "xiii", Product: "XIIIPS2US"}
	got := string(Body(info, "192.0.2.1", 30000, 30001, "192.0.2.1", 30002, 0))
	want := "routerip0=192.0.2.1\r\nrouterport0=30000\r\nrouterlauncherport0=30001\r\n" +
		"natserverip0=192.0.2.1\r\nnatserverport0=30002\r\n"
	if got != want {
		t.Fatalf("bootstrap %q", got)
	}
}

func TestBodySectionedDialect(t *testing.T) {
	info := &game.Info{Slug: "gr2", BootstrapSection: "Servers", BootstrapKeys: sectioned}
	got := string(Body(info, "192.0.2.1", 30010, 30011, "192.0.2.1", 30012, 0))
	want := "[Servers]\r\nRouterIP0=192.0.2.1\r\nRouterPort0=30010\r\nRouterLauncherPort0=30011\r\n" +
		"NATServerIP0=192.0.2.1\r\nNATServerPort0=30012\r\n"
	if got != want {
		t.Fatalf("bootstrap %q", got)
	}
	// A chat port without chat keys adds nothing.
	if again := string(Body(info, "192.0.2.1", 30010, 30011, "192.0.2.1", 30012, 30013)); again != want {
		t.Fatalf("bootstrap with unkeyed chat port %q", again)
	}
}

func TestBodyChatKeysOnlyWithAChatPort(t *testing.T) {
	info := &game.Info{Slug: "eib", BootstrapSection: "Servers",
		BootstrapKeys: append(append([]string(nil), sectioned...), "IRCIP0", "IRCPort0")}
	got := string(Body(info, "192.0.2.1", 30050, 30051, "192.0.2.1", 30052, 30053))
	want := "[Servers]\r\nRouterIP0=192.0.2.1\r\nRouterPort0=30050\r\nRouterLauncherPort0=30051\r\n" +
		"NATServerIP0=192.0.2.1\r\nNATServerPort0=30052\r\nIRCIP0=192.0.2.1\r\nIRCPort0=30053\r\n"
	if got != want {
		t.Fatalf("bootstrap %q", got)
	}
	got = string(Body(info, "192.0.2.1", 30050, 30051, "192.0.2.1", 30052, 0))
	want = "[Servers]\r\nRouterIP0=192.0.2.1\r\nRouterPort0=30050\r\nRouterLauncherPort0=30051\r\n" +
		"NATServerIP0=192.0.2.1\r\nNATServerPort0=30052\r\n"
	if got != want {
		t.Fatalf("bootstrap without chat %q", got)
	}
}

func TestBodyWithoutNATOmitsNATAndChat(t *testing.T) {
	info := &game.Info{Slug: "xiii"}
	for _, nat := range []struct {
		address string
		port    int
	}{{"", 30002}, {"192.0.2.1", 0}} {
		got := string(Body(info, "192.0.2.1", 30000, 30001, nat.address, nat.port, 30003))
		if want := "routerip0=192.0.2.1\r\nrouterport0=30000\r\nrouterlauncherport0=30001\r\n"; got != want {
			t.Fatalf("bootstrap %q", got)
		}
	}
}
