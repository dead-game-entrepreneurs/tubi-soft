# Tubisoft architecture

Tubisoft runs every enabled title in one Go process, with one PostgreSQL account
database and one legacy GS router key. Shared code implements the Ubisoft GS wire
layer and the services common to the titles; a title adapter supplies each game's
wire dialect. `cmd/tubisoft/main.go` registers the adapters explicitly. XIII is
enabled by default; the other titles are opt-in and experimental.

## Package boundaries

| Package | Responsibility |
| --- | --- |
| `cmd/tubisoft` | Registers title definitions, loads configuration, opens storage, loads or creates the router key, runs the server |
| `cmd/tubisoft-admin` | Private maintenance: `ladder -product X [-mode Y]` prints a shared match-result board |
| `cmd/tubisoft-import-sqlite` | One-time copy of the Python service's `accounts.sqlite3` and router key into PostgreSQL |
| `internal/app` | `TUBISOFT_*` configuration and validation, connection and authentication-attempt limits, address-pseudonymizing logs |
| `internal/server` | Builds one runtime per enabled title, binds its listeners, adds the bootstrap and optional services, runs them until shutdown |
| `internal/game` | `Definition`, `Info`, `Profile` and `Base`: the contract between shared services and title adapters; room records |
| `internal/games/<slug>` | Title adapters: `xiii`, `gr2`, `r6`, `bia`, `eib`, `rod`. Product identity, codecs, room schemas, ladders, title services |
| `internal/protocol/gs` | GS frame header, typed data lists, XOR transform, 512-bit RSA, Blowfish and PKCS #8 key encoding |
| `internal/bootstrap` | `gsinit.php` and `/healthz` as a raw HTTP/1.0 server; answers enabled products only |
| `internal/lobby` | Router, launcher and wait-module connections: key exchange, accounts, sign-in handoffs, friends, parent lobby, rooms, proxy queries |
| `internal/lobby/lobbytest` | In-process router harness for protocol tests: real key exchange and framing over in-memory connections, memory store |
| `internal/rooms` | A runtime's transient lobby state: rooms, parent-lobby members, friends channels, match bookkeeping, handoffs |
| `internal/srp` | Experimental reliable-UDP host channel on the router port |
| `internal/nat` | NAT discovery: reports the client's observed game endpoint; not a relay |
| `internal/proxy` | Proxy directory, short-lived proxy handoffs and query envelopes (rankings) |
| `internal/irc` | Earned in Blood's chat server for lobby invitations |
| `internal/ladder` | Shared, account-backed raw-stat ladder for worker match results |
| `internal/results` | Loopback-only HTTP endpoint where authenticated gameplay workers submit results |
| `internal/storage` | `Store` interfaces, PostgreSQL implementation with embedded migrations, memory implementation for tests |

Shared packages never import a concrete title. A title's differences reach shared
code through `game.Profile` hooks and `game.Info` flags, not through checks on the
slug. The exceptions are composition points: `cmd/tubisoft` lists the definitions,
and `internal/server` starts the three title-owned optional services (the 187
relay, the Earned in Blood chat server and the GR2 worker directory).

## The game.Profile contract

A title package exports `Info` and `Definition()`. `game.Info` holds the static
identity (slug, product, display name, game and SDK versions), the three default
ports, the bootstrap section and key spelling, an optional chat port, the default
login notices and capability flags. Flags are false by default; where the Python
service defaulted to true, the Go flag is negated (`NoGameStarted`,
`NoOwnerGameStarted`, `NoRoomJoinMemberResend` and so on).

`game.Definition` pairs that `Info` with a factory, `New(game.Options)`. The
options carry the `Info` after configuration overrides (news text, and
`SupportsRooms` when a GR2 worker directory is configured), the shared
`storage.Store` and a logger tagged with the slug.

`game.Profile` is the hook set: bootstrap rendering, discovery login, parent-lobby
join and records, player-info codecs and endpoints, registration into a
`game.RoomSpec`, group refresh, join results and failures, room updates and
one-way room reports, host operations and member events, friend presence and
location, match start and result events, ranking tables and the title's stored
ladder (`MatchLadder`). A hook returning `nil` values with a `nil` error means
"none". Any error closes the requesting connection; `game.ErrUnsupported`
(through `game.Unsupported`) marks an operation whose wire format the title has
not implemented or verified, and is logged as `UnsupportedOperation`. The server
never substitutes another title's record or a fabricated success.

Adapters embed `game.Base`, which implements every hook with the default (mostly
"unsupported"), and override what their wire format supports. The constructor
must call `Bind` with the outer profile:

```go
type Profile struct{ game.Base }

func New(info game.Info) *Profile {
	p := &Profile{Base: game.NewBase(info)}
	p.Bind(p)
	return p
}
```

Defaults that call other hooks (`LobbyRecord`, `LobbyPlayerUpdate`,
`LadderRankingTable`) dispatch through the bound profile so overrides apply.
Reaching one of those defaults without `Bind` panics. Earned in Blood reuses Road to Hill 30
by embedding the `bia` profile rather than `game.Base` directly.

Discovery and room hosting are separate capabilities. `SupportsDiscovery` lets
GR2 sign in and list its parent directory while `SupportsRooms` stays false;
the worker directory turns rooms on only when it is configured.

## Locking

Each runtime has one `rooms.State` holding its room registry, pending sign-in
handoffs and recently authenticated players, guarded by `State.Mu`. The Python
service ran on one asyncio thread; the Go runtime keeps the same ordering by
holding `Mu` while it handles one message and releasing it only around storage
calls, where Python awaited. Account operations (`lobby` `session.account`) also
take a slot from the bounded password-hashing semaphore; ladder updates and
proxy queries run unlocked without one. Code that resumes after a storage call
must re-check state that another connection may have changed meanwhile.

Sends never block under the lock. Each connection has an ordered outbox; a
recipient whose unsent backlog would exceed 256 KiB
(`lobby.NotificationBacklogLimit`) has stopped reading and is disconnected. The
reliable-UDP probe is called with the lock held. The Earned in Blood chat server
guards its client and channel tables with the same `State.Mu`, and writes through
a bounded per-client queue. Runtimes share no lobby state, so titles never
contend for each other's lock.

## Accounts are global; ladders and sessions are per title

Every runtime receives the same `storage.Store`. Accounts, friends, ignores,
countries and the router key are global: creating a name in one game reserves it
in every game, there is one credential and one last-login time, and an existing
account works in a newly enabled title without copying. Names match through a
case-folded key (`storage.Fold`, matching Python's `str.casefold()` so imported
keys stay valid). Passwords are scrypt hashes (N=16384, r=8, p=1, 32 bytes) with a
per-account salt, unchanged from the Python service. The bootstrap's optional
`user` query is neither authentication nor a routing identity, and is not logged.

Ladders are per title. Each title that stores results adds an interface in its own
file of `internal/storage` (`R6Ladders`, `BIALadders`; the shared worker ladder is
`ResultLadder`), implemented by both `*Postgres` and `*Memory`, with its own
migration. The adapter type-asserts the `Store` it receives to the interface it
needs. Current tables:

| Migration | Tables |
| --- | --- |
| `0001_accounts.sql` | `accounts`, `friends`, `ignores`, `countries`, `router_keys` |
| `0002_ladder.sql` | `ladder_events`, `ladder_results` (shared worker results; see [shared ladder](shared-ladder.md)) |
| `0003_r6.sql` | `r6_ladder` |
| `0004_bia.sql` | `bia_ladder`, `eib_ladder`, `eib_skirmish` |

Migrations are embedded, applied in filename order with no gaps, each with its
version record in one transaction under a PostgreSQL advisory lock. A database
migrated by a newer binary is refused.

Sessions stay with their game. Each runtime owns its handoff maps, room registry,
UDP host channel and NAT tokens. A GR2 handoff cannot be redeemed on the XIII
listener even with the same username and source address
(`internal/server` `TestOneStoreAuthenticatesBothGamesButHandoffsDoNotCrossTitles`).
Room names are not global and can repeat; room IDs are local to a runtime. The
same account can be signed in to several titles at once. Within a title, handoffs
still correlate by `(IP, account)`, which is not the original GS session-token
model. Rooms and handoffs stay in memory: a restart must not advertise a match
whose host is gone.

## Listeners

`internal/server.Run` builds each enabled title in `TUBISOFT_GAMES` order. For
every title it creates the profile, a fresh `rooms.State`, the reliable-UDP probe
and proxy handoffs, the `lobby` server and the NAT service, then binds on
`TUBISOFT_BIND_IP`:

- router TCP and host UDP on the router port,
- launcher TCP (served by the same `lobby` server),
- NAT UDP,
- the chat TCP port for `eib`, and the relay UDP pool for `rod` in relay mode.

The bootstrap binds `TUBISOFT_HTTP_BIND:TUBISOFT_HTTP_PORT` and serves the
`gsinit.php` body each enabled profile rendered with `TUBISOFT_ADVERTISE_IP` and
its ports. The results API binds `127.0.0.1:TUBISOFT_RESULTS_PORT` when it is
configured. Every listener is bound before any is served, so a port conflict
fails startup; once running, the first service to fail stops the process.

The service uses host networking. Clients therefore arrive with their real
source addresses, which room records, NAT replies and handoffs depend on.
A title is known from the listener that accepted the connection: an initial
login does not reliably identify a title (several use version `1.0`), and
several clients may share an IP address.

## Enabling games

| Slug | Product | Router TCP/host UDP | Launcher TCP | NAT UDP | Extra | Readiness |
| --- | --- | --- | --- | --- | --- | --- |
| `xiii` | `XIIIPS2US` | 30000 | 30001 | 30002 | | Default open beta; two-client gameplay exercised |
| `gr2` | `GHOSTRECON2PS2` | 30010 | 30011 | 30012 | worker directory | Experimental; shared login/lobby and worker join to Ready verified; full gameplay pending |
| `r6` | `RAINBOWSIX3PS2US` | 30020 | 30021 | 30022 | | Experimental; two retail clients (PCSX2) hosted, joined and played rated matches; more than two players and dedicated-server stages untested |
| `bia` | `BROTHERSINARMSPS2US` | 30030 | 30031 | 30032 | | Experimental; two retail clients (PCSX2) played Friendly and Ladder matches, including a next round; friend joining; stored ladder (Tubisoft's own SCORE) on the Stats screen |
| `rod` | `RODPS2US` | 30040 | 30041 | 30042 | relay UDP 30400-30431 (opt-in) | Experimental; retail registration/login, discovery, hosting and a two-PC room join; race gameplay and retry/rejoin reliability pending |
| `eib` | `BIAEIBPS2US` | 30050 | 30051 | 30052 | chat TCP 30053 | Experimental; two retail clients (PCSX2) played Adversarial and skirmish Ladder rounds, read the boards and joined a friend |

Set `TUBISOFT_GAMES` to a comma-separated list, for example `xiii,r6`. XIII keeps
`TUBISOFT_ROUTER_PORT`, `TUBISOFT_LAUNCHER_PORT` and `TUBISOFT_NAT_PORT`; every
other title reads `TUBISOFT_<SLUG>_ROUTER_PORT`, `_LAUNCHER_PORT`, `_NAT_PORT`
(and `TUBISOFT_EIB_CHAT_PORT`). Unknown or repeated slugs, invalid ports and
ports that overlap another title, the bootstrap or the results API fail
configuration before anything binds. `compose.yaml` passes every title's
settings, so enabling one needs only the `.env` change; its ports open only when
it is enabled. The GR2 overlay (`deploy/compose.gr2.yaml`) sets
`TUBISOFT_GAMES=xiii,gr2`, the worker overlay adds the worker directory, and
the 187 relay overlay enables forced relay mode.

Title notes, with evidence and remaining gaps, are under `docs/games/<slug>/`:
[XIII](games/xiii/network-protocol.md), [GR2](games/gr2/network.md) and its
[workers](games/gr2/workers.md), [Rainbow Six 3](games/r6/network.md),
[Brothers in Arms](games/bia/network.md),
[Earned in Blood](games/eib/network.md) and [187 Ride or Die](games/rod/network.md).

## Adding another title

1. Map its product/version, bootstrap parser, crypto, GS message constructors and
   callbacks from the owned disc. Record verified layouts and their evidence under
   `docs/games/<slug>/`. Keep extracted code, configuration, credentials and
   captures outside the publication boundary.
2. Create `internal/games/<slug>` with `Info`, `Definition()` and a `Profile` that
   embeds `game.Base` and calls `Bind`. Give it distinct default ports. Reuse the
   shared transport and account code where the evidence supports it, and leave
   `SupportsRooms` false while the room contract is incomplete. Do not copy
   another title's payload layout solely because the message number matches.
3. Implement the hooks the title needs: registration into `RoomSpec`, parent and
   launcher records, discovery flags, join endpoint, player-info port, host
   updates and membership events. Return `game.Unsupported` for anything not yet
   traced.
4. Register the definition in `definitions()` in `cmd/tubisoft/main.go`. Port
   variables follow from the slug; add them, with any title settings, to
   `compose.yaml` and `.env.example`.
5. For stored data, add an interface in a new file of `internal/storage`,
   implemented by `*Postgres` and `*Memory`, and the next numbered migration in
   `internal/storage/migrations`. If the Python service already held that data,
   add an importer file to `cmd/tubisoft-import-sqlite` that appends to
   `importers` in `init()`.
6. Test codecs with synthetic fixtures, and the protocol with
   `internal/lobby/lobbytest` (`lobbytest.New(t, profile, storage.NewMemory(), nil)`
   returns a harness whose clients use real key exchange and framing). Add a cross-title isolation
   case for any newly shared state. Storage tests run against the memory store
   and, with `scripts/test-postgres`, PostgreSQL.
7. Verify account/login, host, browser, join, NAT, several rounds and host
   departure with retail clients. Promote the room capability only when the
   adapter is complete enough for testing, and record retail coverage separately
   from service tests.

Validation commands are `scripts/go test ./...`, `scripts/go vet ./...` and
`scripts/test-postgres -race ./...`. CI runs `gofmt`, `go mod tidy -diff`, vet
and the race detector against PostgreSQL. Protocol tests establish server
behavior, not retail acceptance.
