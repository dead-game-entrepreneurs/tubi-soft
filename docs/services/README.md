# Services

Tubisoft is built from the services the original Ubisoft Game Service had
(names from the [ubi-gs](https://github.com/michal-kapala/ubi-gs) wiki). A
title in `internal/games/<slug>` lists the services it uses in its
`title.Definition` and supplies a small codec or a few hooks for each. Read
[the architecture](../architecture.md) for the runtime, sessions, dispatch and
events these pages assume. Message numbers are hexadecimal; lobby subtypes are
the decimal strings the games send.

| Service | Package | Role | Page |
| --- | --- | --- | --- |
| GSConnect | `service/gsconnect` | HTTP `/gsinit.php` bootstrap: tells a title its router, launcher, NAT (and IRC) addresses | [gsconnect.md](gsconnect.md) |
| Router | `service/router` | key exchange, account creation and sign-in, wait-module address and login, heartbeat, login notices, sign-in handoffs | [router.md](router.md) |
| Proxy | `service/proxy` | service directory on the wait connection and the ranking-query proxy route (sender 8 to receiver 11) | [proxy.md](proxy.md) |
| Friends | `service/friends` | wait-module friends: friends login, stored friends, presence, messages, ignore list, search, player info, profile update | [friends.md](friends.md) |
| Chat (IRC) | `service/chat` | Blowfish-wrapped IRC on its own TCP port for friend invitations (Earned in Blood) | [chat.md](chat.md) |
| Lobby | `service/lobby` | lobby-server login, every `d1` lobby operation, launcher registration; rooms, parent lobbies, membership | [lobby.md](lobby.md) |
| Match | `service/match` | match lifecycle on the lobby: results (30), round start (17), recorded finish (45) | [match.md](match.md) |
| Host channel | `service/hostchannel` | reliable UDP channel on the router port for a hosting client (XIII) | [hostchannel.md](hostchannel.md) |
| NAT | `service/nat` | NAT discovery on the title's NAT UDP port | [nat.md](nat.md) |
| Relay | `service/relay` | UDP peer relay for peer-hosted titles (forced by default, adaptive on request), proved through NAT | [relay.md](relay.md) |
| Ladder and results | `service/ladder`, `service/results` | shared raw-stat match ladder and the private worker results API | [ladder.md](ladder.md) |
| Stats | `service/stats` | the public, read-only `/api/v1/stats` document: player counts and rooms per title | [stats.md](stats.md) |

## Composition at a glance

`title.Assemble` registers services in this order, which sets precedence for
shared message types and the order of close hooks: proxy, router, friends,
lobby, match, host channel; it refuses a title without a `Connectivity`
declaration. `internal/server` then adds the relay (in the title's mode), chat,
NAT and GSConnect, which register no TCP message handlers.

| Title | Router hooks | Proxy | Friends | Lobby | Match | Host channel | NAT order | Chat | Relay |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `xiii` | none | - | basic | rooms (launcher) | - | XIII codec | low byte first | - | forced (adaptive opt-in: stay in room) |
| `gr2` | notices | `ladderquery` | basic | discovery; rooms with a worker | - | unsupported | low byte first | - | dedicated |
| `r6` | notices | `ladderquery` | full, country update | lobby-created rooms, members | with R6 ladder | unsupported | low byte first | - | forced (adaptive opt-in: operation 34) |
| `bia` | notices | `ladderquery` | full, custom presence | lobby-created rooms, members, friend joining | with versus ladder | unsupported | high byte first | - | forced (adaptive opt-in: operation 34) |
| `eib` | failures, notices | `ladderquery` | as BiA plus IRC ID | as BiA, two parent lobbies | with versus ladders | unsupported | high byte first | yes | forced (adaptive opt-in: operation 34) |
| `rod` | failures, notices | - | full | lobby-created rooms, members | no ladder | unsupported | high byte first | - | forced (adaptive opt-in: stay in room) |

"Basic" friends answers only the friends login, the empty ignore list, friends
disconnect and the player's own info. "Unsupported" host channel means the
router UDP socket is still bound but every host operation is refused (see
[hostchannel.md](hostchannel.md)). BiA, EiB and R6 require a store that keeps
their ladders (their `Build` fails otherwise); BiA and EiB run without a ladder
only when the store is nil.

## Tests

Run any service's tests with the pinned toolchain, for example:

```sh
scripts/go test ./internal/service/... ./tests/service/...
scripts/go test ./tests/service/lobby/...
```

The framework's own tests (dispatch order, outbox bound, frame limit) are in
`tests/service/dispatch_test.go` and `internal/service/outbox_test.go`. Shared harnesses:

| Package | What it gives a test |
| --- | --- |
| `tests/support/servicetest` | one runtime over in-memory connections with real key exchange and GS framing, chosen source addresses, memory store |
| `tests/support/lobbytest` | the lobby on `servicetest` with handoffs, a test launcher login, a recording host channel and two small codecs |
| `tests/support/titletest` | a whole title built and assembled exactly as `internal/server` does |
