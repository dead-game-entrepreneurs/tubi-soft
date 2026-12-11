# Stats

Package `internal/service/stats`. Index: [services](README.md).

## Role

The public, read-only `revival-stats/v1` document that every revival service
serves, so one website can show who is online across all of them. The shared
contract is [docs/stats-api.md](../stats-api.md) (a verbatim copy, with the
schema in `tests/support/statstest/testdata/stats-v1.schema.json`); this page
says how Tubisoft fills it.

`GET /api/v1/stats` is answered by [GSConnect](gsconnect.md) on the bootstrap
listener (`TUBISOFT_HTTP_BIND:TUBISOFT_HTTP_PORT`, loopback by default), next to
`/healthz`. The nginx templates in `deploy/` forward only `/gsinit.php`, so the
document is reachable over loopback only. A standalone host that binds the
bootstrap listener to a public address (`TUBISOFT_HTTP_BIND=0.0.0.0`) also
publishes the document; it holds no names or addresses, so that is safe, but it
is not the intended path.

## Building the document

`stats.Build` walks the enabled titles in registration order (`cmd/tubisoft`'s
`definitions()`, whatever the order of `TUBISOFT_GAMES`). For each it takes the
title's `Runtime.Mu`, calls `(*lobby.Service).Snapshot`, and releases the lock;
nothing reads storage. `slug`, `name` and `platform` come from `game.Info`
(`Slug`, `Name`, `Platform`; `DisplayName` is the wire name and stays as it
was).

| Field | Tubisoft source |
| --- | --- |
| `players_online` | connected clients: distinct pairs of source address and account with a live TCP session on the title (a verified router or launcher login, `Session.Account`, or a redeemed wait-module or lobby handoff, `Session.User` case-folded). One client's router, wait-module and lobby connections count once; the same account signed in from two addresses counts twice. Two consoles behind one address on one account count once, as the lobby also cannot tell them apart |
| `players_in_lobbies` | those clients that own or are recorded in one of the listed rooms (room members, parent-lobby members whose group is an active room, hosted rooms' owners). Players in a parent lobby (the permanent channel every title joins after sign-in) are not counted: parent lobbies are not listed |
| `lobbies[]` | the title's active rooms, hosted or dedicated, in creation order. Pending registrations (a launcher room whose host has not signed in yet) are left out |
| `id` | the room's group ID, a server counter (negative for R6, whose game rooms use non-positive IDs) |
| `players` | `Room.PlayerCount`: hosted rooms count members plus the owner; dedicated rooms report the worker's count |
| `max_players` | the room's player limit from its registration or update; `null` when it is not a positive number |
| `game_type`, `map`, `attributes` | the title's lobby codec, `RoomStats(room)` (below) |

### Waiting and playing

The lobby records rounds on the room (`Room.RoundStarted`, `Room.RoundState`)
from the Game Service's own round operations, the same ones the [match
service](match.md) uses:

- an accepted operation 17 from the room's owner (a lobby room update, or a
  host-channel operation for XIII) starts a round: `state` becomes `playing`,
  `started_at` is its time, and its second value (the title's round state, for
  example R6's game mode) is kept as `RoundState`;
- the owner's operation 45 (round end) returns the room to `waiting` and clears
  `started_at`. `RoundState` keeps the latest round's value.

A dedicated server's room is `playing` while its worker reports at least one
player; `started_at` is when the count rose above zero.

### Game-dependent fields

`lobby.Rooms` has a `RoomStats(*Room) RoomStats` hook. `lobby.Base` returns
nothing (`null`, `null`, `{}`), and each title overrides it only with what its
notes establish; the shared lobby never looks at a slug. `stats.Build` drops
attribute keys and values the schema does not allow and shortens `game_type`
and `map` to 128 characters, so a codec mistake cannot break the contract.

| Title | `game_type` | `map` | `attributes` | Notes |
| --- | --- | --- | --- | --- |
| `xiii` | `game type N` (raw index) | `map N` (raw index) | `frag_limit`, `time_limit`, `private` | [XIII](../games/xiii/network-protocol.md#stats) |
| `gr2` | Assault, Onslaught or Team Survival | `ST01`-`ST10` | none | [GR2](../games/gr2/workers.md#stats) |
| `r6` | Survival, Team Survival or Sharpshooter, from the latest round | `null` | none | [R6](../games/r6/network.md#stats) |
| `bia` | `null` | `null` | `password_protected` | [BiA](../games/bia/network.md#stats) |
| `eib` | Adversarial or Skirmish | `null` | `password_protected`; `game_mode` and `mission_type` for a skirmish round | [EiB](../games/eib/network.md#stats) |
| `rod` | `null` | `null` | `password_protected` | [187](../games/rod/network.md#stats) |

## Privacy

The document carries counts and game settings only: no account, persona or
room names, no addresses or ports, no chat. Room names are left out because the
games often default them to the host's name. Tests assert that the synthetic
account names, room names and addresses they use never appear in the body.

## Tests

| Test | Covers |
| --- | --- |
| `tests/games/r6/stats_test.go` | a whole R6 title: two players, a hosted room, a Team Survival round and its end, schema and privacy |
| `tests/games/xiii/stats_test.go`, `tests/games/gr2/stats_test.go` | XIII's description and host-channel rounds; GR2's dedicated match and the no-worker case |
| `tests/games/eib/stats_test.go` | the EiB, BiA and 187 codecs |
| `tests/service/stats/stats_test.go` | idle titles in order, UTC timestamps, schema limits on codec values |
| `tests/service/gsconnect/stats_test.go` | the HTTP response, a build failure, no provider |
| `tests/server/stats_test.go` | the real server: registration order, an idle title still listed, a signed-in count, headers |
