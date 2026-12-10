package stats_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubi-soft/internal/games/bia"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/games/xiii"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/stats"
	"github.com/dead-game-entrepreneurs/tubi-soft/tests/support/statstest"
	"github.com/dead-game-entrepreneurs/tubi-soft/tests/support/titletest"
)

// Every given title appears, in order, even with nobody online.
func TestIdleTitlesAppearInOrder(t *testing.T) {
	now := time.Date(2026, 12, 10, 15, 43, 0, 0, time.FixedZone("fixture", 3600))
	r := titletest.New(t, rod.Definition(), nil)
	b := titletest.New(t, bia.Definition(), nil)
	body, err := stats.Build([]stats.Title{
		{Info: *r.RT.Info, RT: r.RT, Lobby: r.Title.Lobby}, {Info: *b.RT.Info, RT: b.RT, Lobby: b.Title.Lobby},
	}, now)
	require.NoError(t, err)
	doc := statstest.Validate(t, body)
	require.Equal(t, "2026-12-10T14:43:00Z", doc.GeneratedAt)
	require.Len(t, doc.Games, 2)
	require.Equal(t, "rod", doc.Games[0].Slug)
	require.Equal(t, "187 Ride or Die", doc.Games[0].Name)
	require.Equal(t, "bia", doc.Games[1].Slug)
	require.Equal(t, "Brothers in Arms: Road to Hill 30", doc.Games[1].Name)
	for _, game := range doc.Games {
		require.Zero(t, game.PlayersOnline, game.Slug)
		require.Zero(t, game.PlayersInLobbies, game.Slug)
		require.NotNil(t, game.Lobbies, game.Slug)
		require.Empty(t, game.Lobbies, game.Slug)
	}
}

// codec is XIII's lobby codec reporting fixed stats, some outside the schema, for every room.
type codec struct {
	*xiii.LobbyCodec
	stats lobby.RoomStats
}

func (c *codec) RoomStats(*lobby.Room) lobby.RoomStats { return c.stats }

// A codec's values that the schema does not allow are dropped or shortened, not served.
func TestCodecValuesAreKeptWithinTheSchema(t *testing.T) {
	h := titletest.New(t, xiii.Definition(), nil)
	long := strings.Repeat("é", 200)
	c := &codec{LobbyCodec: xiii.NewLobbyCodec(xiii.Info), stats: lobby.RoomStats{GameType: long, Map: "map 1",
		Attributes: map[string]any{"ok": 1, "Bad": true, "list": []int{1}, "nested": map[string]any{},
			"fine_key": "value", "ratio": 0.5}}}
	c.Bind(c)
	registration := []gs.Value{gs.S("12"), gs.S("1"), gs.L(
		gs.S("launcher"), gs.S("1"), gs.S("Fixture room"), gs.S(xiii.Info.Product), gs.S("6"), gs.S("0"), gs.S("0"),
		gs.B(nil), gs.B([]byte{0}), gs.S(""), gs.S("1.0"), gs.S(xiii.Info.SDKVersion), gs.S("0"),
		gs.S("198.51.100.20"), gs.S("7777"), gs.B(nil))}
	h.Locked(func() {
		h.Title.Lobby.Options().Codec = c
		room, err := h.Title.Lobby.Register("fixtureowner", "198.51.100.20", registration)
		require.NoError(t, err)
		require.NotNil(t, h.Title.Lobby.Activate(room.ID, room.Owner, room.PeerIP))
	})
	game, body := statstest.Title(t, h)
	require.Len(t, game.Lobbies, 1)
	room := game.Lobbies[0]
	require.Equal(t, []rune(long)[:128], []rune(*room.GameType))
	require.Nil(t, room.MaxPlayers, "a zero player limit is unknown")
	require.Equal(t, map[string]any{"ok": 1.0, "fine_key": "value", "ratio": 0.5}, room.Attributes)
	statstest.RequireAbsent(t, body, "Fixture room", "fixtureowner", "198.51.100.20", "7777")
}
