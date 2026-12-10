# Architecture

Tubisoft is organized the way the original Ubisoft Game Service was: as a set of
cooperating **services**. A title doesn't implement "a server"; it picks the
services it uses and supplies small title-specific codecs for each. Someone adding
a game reads the service docs, not a 3,000-line router.

The service names follow the original system as documented by the
[ubi-gs](https://github.com/michal-kapala/ubi-gs) reverse-engineering wiki
(GSConnect, Router, Lobby, Proxy, IRC, NAT, CD-Key) plus the wait module's friends
service. Message numbers in this document are hexadecimal.

## Runtime, sessions and services

`internal/service` is the framework:

- **Runtime**: one enabled title. It holds the title's services, its sessions and
  one state lock, `Runtime.Mu`. The Python service ran on one asyncio thread; Go
  reproduces its ordering by holding `Mu` while a message is handled and while UDP
  services and timers touch shared state. `Session.Unlocked` and `Session.Storage`
  release it around storage calls, exactly where Python awaited.
- **Session**: one TCP connection (router, launcher or wait module). It owns the
  ordered, bounded outbox (256 KiB; a client that stops reading is dropped), the
  Blowfish keys, and two identities: `Account` (verified by a router or launcher
  login) and `User` (the wait-module or lobby identity). Services keep their own
  per-session state with `service.State(s, key)`.
- **Dispatch**: services register handlers by message type, separately for plain
  (XOR) and encrypted (Blowfish) messages. Handlers for one type run in
  registration order until one handles the message, so services are registered in a
  fixed order (below) and overlapping types keep the original precedence. A
  message nobody handles closes the connection, as the Python router did.
- **Events**: typed topics (`service.Topic[T]`) delivered synchronously under
  `Mu`. A service publishes facts it owns (a room was removed, a lobby member
  moved); others subscribe instead of reaching into its state.
- **Close hooks** run in registration order when a session ends.

Services depend on each other only through small interfaces declared by the
consumer (`friends` needs "list lobby members", not the whole lobby). An arrow
reads "depends on"; the graph is acyclic:

```
gsconnect     proxy     ladder ◄── results

router ◄── lobby ◄── friends ◄── chat
   ▲        ▲  ▲
   │    match  relay ──► nat
   └── hostchannel ──► lobby
```

Where a service needs to call back into one that depends on it, the dependent
attaches itself after construction (the lobby's `AttachMatch`,
`AttachHostChannel`, `AttachRelay`, `AttachFriends`), so imports stay one-way.
NAT reaches the relay through the mapper function the relay hands it.

## Services

| Package | Original role | Owns | Title supplies |
| --- | --- | --- | --- |
| `service/gsconnect` | GSConnect bootstrap (`/gsinit.php`) | HTTP listener, INI dialects | section and key names (in `game.Info`) |
| `service/router` | Router: connectivity and sign-in | key exchange `db`; encrypted `01` new user, `66` login, `66` launcher login; `5d` wait-module address; `4d` wait-module login; `3a` heartbeat; `de` login notices; sign-in **handoffs** | account-failure replies, login notices |
| `service/proxy` | Proxy: ladders and persistent data | `cc` service directory on the wait connection; the proxy route (sender 8 → receiver 11): `66` login, `4d` ticket, `5d` redirect, `3a` heartbeat, `cc` queries | service names, ranking tables |
| `service/friends` | wait module friends and presence | `4e` friends login, `4b` add, `4c` remove, `58` message, `4f`/`50` ignore, `54` ignore list, `5c` disconnect, `08` search, `13` player info, encrypted `62` profile update; presence | presence codes, player-info ID, which features are on |
| `service/chat` | IRC in-game chat | its own TCP port | — (enabled or not) |
| `service/lobby` | Lobby server: matchmaking | `d2` lobby-server login, every `d1` lobby operation, launcher `d5` registration and `d9` groups; rooms, parent lobbies, membership | lobby codec (directory, rooms, member records) and behavior options |
| `service/match` | match lifecycle on the lobby | `d1` results (30, handed over by the lobby for member-lobby titles), round start after an accepted 17, recording after a completed 45 report; match bookkeeping | match events and an optional ladder |
| `service/hostchannel` | reliable UDP host channel | router UDP port: host login, host operations, member notifications | host-operation and member-event codec |
| `service/nat` | NAT traversal | NAT UDP port | address byte order, lookup layout (with or without a username) |
| `service/relay` | peer relay for NAT and CGNAT (Tubisoft addition) | UDP port pool per title, leases, forwarding | endpoint rewriting codec (forced relay by default), optional adaptive failure signal for the operator's opt-in |
| `service/ladder`, `service/results` | shared match results | raw-stat ladder; loopback worker ingestion | — |
| `service/stats` | public online stats (Tubisoft addition) | the `revival-stats/v1` document GSConnect serves at `/api/v1/stats`, from each lobby's snapshot | a lobby codec's `RoomStats` (game type, map, settings) |

Build order (`title.Assemble`), which sets precedence for message types two
services share and the order of close hooks: **proxy, router, friends, lobby**.
Match, the host channel and the relay register no TCP handlers; they hook into
the lobby. For example, a proxy-route `4d` ticket is tried before the router's
wait-module `4d` login, and friends' close hook runs before the lobby's, as
Python's `finally` block did.

Some services are always present: the router, GSConnect, NAT and the host channel
(a title without a host-channel codec still answers the reliable-UDP transport
but refuses host operations, as every Python runtime did). The others exist only
when a title composes them.

## Titles

`internal/games/<slug>` holds a title's identity (`game.Info`: slug, product,
versions, default ports, relay pool, chat port, bootstrap dialect, news) and its `title.Definition`,
whose `Build` returns the services it composes:

```go
func Definition() title.Definition {
	return title.Definition{Info: Info, Build: func(env title.Env) (title.Services, error) {
		lobbyCodec := newLobbyCodec(env.Info)
		return title.Services{
			Router:  router.Options{Notices: notices(env.Info.News)},
			Friends: &friends.Options{Full: true, Presence: presence},
			Lobby:   &lobby.Options{Codec: lobbyCodec, Discovery: true, Rooms: true, LobbyCreate: true, Members: true},
			Match:   &match.Options{Codec: matchCodec{}, Ladder: ladder},
			// Chat: true, HostChannel: hostCodec{}
			NATBigEndian: true,
			// Mandatory: Dedicated, or a relay codec (and optional Adaptive).
			Connectivity: title.Connectivity{Relay: relayCodec{}},
		}, nil
	}}
}
```

An optional service a title doesn't list isn't there at all: its messages are
unhandled and close the connection, as unsupported operations did.

Titles plug in in two ways. Small services take plain functions in their
options (router notices and account failures, proxy rankings, friends presence
and player-info IDs). Services with many hooks take a codec interface: the lobby
codec embeds `lobby.Base`, which supplies the original defaults (call
`Bind(self)` so defaults that call other hooks reach your overrides); the match,
host-channel and relay codecs are small interfaces implemented directly. Codecs
can reuse service helpers such as `lobby.GroupRecord`.

`internal/server` builds one runtime per enabled title from its definition, in the
order above, starts the relay in the title's connectivity mode (see
[relay](services/relay.md)), enables chat when the title has it, polls
dedicated servers for titles that have them, and binds every listener before
serving.

## State and storage

Accounts, friends, ignores and countries are global across titles; ladders are per
title. `internal/storage` defines the shared `Accounts` interface and one interface
per kind of stored data, each implemented by the PostgreSQL store and the memory
store used by tests. Migrations are embedded SQL applied under an advisory lock.
Rooms, sessions, handoffs and presence are transient and reset on restart.

## Adding a title

1. Record its build, product and protocol evidence under `docs/games/<slug>/`.
2. Create `internal/games/<slug>` with `Info` (its README `Name` and
   `Platform` for the [stats document](services/stats.md), and taking the next slot in
   [ports](ports.md) for `DefaultPorts`, and for `RelayPool` if it is
   peer-hosted; a dedicated title leaves `RelayPool` zero), `Definition()` and the
   codecs for the services it uses; the [service pages](services/README.md)
   list each service's hooks and defaults. Declare its `Connectivity`:
   dedicated, or peer-hosted with a relay codec, which defaults to forced
   relay. An optional `Adaptive` signal lets operators opt in to adaptive
   mode; declare one only with its failure and success signals and their
   evidence documented under `docs/games/<slug>/`. Override the lobby codec's
   `RoomStats` only with game settings the notes establish, and add a "Stats"
   section to them.
3. Persistent data: add a storage interface in `internal/storage`, implement it
   in both the PostgreSQL and the memory store (titles type-assert `env.Store`),
   add a migration and (if it existed in the Python service) an importer under
   `cmd/tubisoft-import-sqlite`.
4. Register it in `definitions()` in `cmd/tubisoft/main.go`, and add it to the
   registered-title list in `tests/title/connectivity_test.go`.
5. Configuration: Compose passes each `TUBISOFT_<SLUG>_*` setting explicitly, so
   add the title's settings to `compose.yaml` and `.env.example`, and its product
   to the Compose bootstrap check in `.github/workflows/ci.yml`.
6. Add its rows to the README games and ports tables, the [ports](ports.md) slot
   table and the [composition table](services/README.md).
7. Test it over the wire in `tests/games/<slug>` with `tests/support/titletest`,
   which assembles the title exactly as the server does.

## Service pages

Each service has a page under [`docs/services/`](services/README.md): what it
was in the original Game Service, every message or datagram it takes and under
which conditions, its options, the codec or hooks a title supplies and their
defaults, its collaborators, events and close hooks, the titles that compose
it, and where its tests live. Start from the [index](services/README.md).

## Tests

Tests use [testify](https://github.com/stretchr/testify) (`require` by default,
`assert` only where a test deliberately keeps going) and follow a hybrid layout:

- Suites that exercise a package through its public API — wire-level service and
  title tests, the server end-to-end test, storage behind its interfaces — live in
  `tests/`, mirroring the source path without `internal/` (for example
  `tests/service/lobby`, `tests/games/r6`), as external `_test` packages.
- Unit tests that need a package's unexported internals stay next to the code as
  in-package tests (for example the outbox, NAT and host-channel internals, storage
  rows, and the `package main` importer). Nothing in a package's API is exported
  only for tests; where an external `_test` package needs an internal, the
  package's `export_test.go` exposes it, which works only for test files in the
  package's own directory (as `internal/service/relay` does), not for suites
  under `tests/`.
- Shared harnesses live in `tests/support`: `servicetest` (one runtime over
  in-memory connections with a real key exchange), `titletest` (a whole title as
  the server assembles it), `lobbytest`, `biatest` (Brothers in Arms sign-in,
  rooms and NAT proof), `statstest` (the stats schema and privacy checks), and
  small fixtures for storage, the host channel, the relay and the results API.

`scripts/go test ./...` runs everything; `scripts/test-postgres -race ./...` adds
the PostgreSQL-backed cases.
