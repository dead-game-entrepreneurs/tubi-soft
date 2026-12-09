# Relay

Package `internal/service/relay`. Index: [services](README.md).

## Role

The original Game Service had no relay: peers connected directly after NAT
discovery, which fails behind many home NATs and every carrier-grade NAT.
Tubisoft relays gameplay for every peer-hosted title (generalized from the
Python service's `rod_relay.py`). It is opaque UDP forwarding for
authenticated room members: each socket of the title's port pool stands for
one player to the others, so a room relays as many players as the title
allows. A player's mapping is proved through a [NAT](nat.md) token (at
sign-in or later) and then confirmed on that player's signed-in
[lobby](lobby.md) connection. Native game
datagrams are never decoded or rewritten; the title's codec reads and
rewrites only the GS records that name endpoints.

## Connectivity and modes

Every title declares its `title.Connectivity` in its `Build` result, and
`title.Assemble` refuses a title without one:

| Declaration | Meaning |
| --- | --- |
| `Dedicated: true` | players connect out to public dedicated servers (GR2); no relay, no pool |
| `Relay: codec` | peer-hosted; the codec below is mandatory |
| `Relay: codec, Adaptive: &relay.Adaptive{ConnectTimeout, Success}` | peer-hosted with a direct-attempt signal (below), which lets the operator opt in to `adaptive` |

The operator's `TUBISOFT_<SLUG>_RELAY_MODE` (`title.Connectivity.Mode`):

| Mode | Default when | Behavior |
| --- | --- | --- |
| `relay` | every peer-hosted title (unset or empty) | forced relay for every player, as the Python service ran 187's relay |
| `adaptive` | never (operator opt-in) | direct first; a host is relayed after one of its direct attempts fails, through leases held since the players' NAT proofs. Only for a title that declares `Adaptive` (every peer-hosted title does today); requesting it for one without is a configuration error |
| `direct` | never | no relay; an operator override for LAN testing. Startup logs `relay disabled; players behind NAT may be unable to host` at warn |

Forced relay is the default for every peer-hosted title because adaptive
mode depends on each title's failure signal, and a retail test showed one
that cannot recover: an XIII guest whose direct connection failed stayed in
the room past `StayedInRoom`'s 60 s, so no failure was recorded and its next
join got the direct endpoint again ([XIII connectivity](../games/xiii/network-protocol.md#connectivity)).
The clients take one endpoint per join and report no connection result to
the server, so the server cannot recover within an attempt either.

A dedicated title accepts no mode setting. Startup logs one `connectivity`
line per title with its mode and pool.

`relay.Unsupported(slug)` is a placeholder codec for a title whose relay is
not written yet: an unset mode is a startup error, explicit `direct` runs with
the warning above (reason `relay codec not implemented for <slug>`), `relay`
or `adaptive` is a configuration error, and a relay refuses to start with it. No registered
title uses it.

## Flow

All relay state is guarded by `Runtime.Mu`. The lobby and the host channel
call in with it held; `Observe` (from NAT), the receive loops and the sweep
take it themselves. A player is a `lobby.Peer` from `Lobby.RelayPeers()`: the
parent-lobby members of a members title (then owners of active rooms that are
not members); for other titles one peer per address and account (`Key` is its
`lobby.Member`), shared by its lobby-server sessions, its launcher sessions (a
host proving its mapping before it registers) and its pending or active rooms
(a host signed in on the host channel); its `Room` is the active room it is
recorded in, else the active room it hosts.

| Step | Trigger | Behavior |
| --- | --- | --- |
| 1. NAT proof | a NAT game-socket probe; NAT calls `Observe(request, observed)` as its mapper | Needs the runtime's product and SDK version (or its game version: Brothers in Arms and Earned in Blood end the lookup with `1.0`, `[id, username, product, "1.0"]`; another title's lookup is declined with reason `other-title`), an observed IP other than the relay's own address, and a known player: the one peer with the observed IP and the request's username (the account the lookup names, `["1", [id, username, product, sdk]]`), or with no such peer a signed-in player, `Lobby.SignedIn(ip, username)` (any connection of the title from that IP signed in as that account: router or launcher login, wait-module or lobby handoff). An **anonymous lookup** (`title.Services.NATAnonymous`, XIII: `["1", [id, product, sdk, version]]`, no username) reserves a lease held for the observed address (one per game endpoint, at most 8 unclaimed per address) when anyone is signed in or a relay peer there, else it is declined (`not-signed-in`); the account there that publishes the lease port claims it, as in the Python relay ("NAT-token proof creates a pending lease; TCP publication admits it"). That is a **sign-in proof**: Brothers in Arms, Earned in Blood and R6 run NAT discovery once per sign-in, before the lobby login and the parent join. Its lease is *held* for the account and address (no peer yet) and stays pending until `Confirm` or `Room` binds it, the player's last signed-in connection closes, or 30 minutes pass (`SignInDuration`); a player keeps its oldest held lease plus at most one later candidate (a NAT claim proves no account), a further proof replaces the candidate, and `Confirm` retires the ones it does not pick. A player already in the lobby keeps at most one unconfirmed lease: a proof from a new endpoint replaces it (`replaced`), so one player cannot fill the pool. Observe reuses the player's lease for the same endpoint, else leases the first free pool port (not leased, past its 5 s reuse delay). **Forced:** NAT reports the lease in the codec's `NATView` (below); an unknown player, the relay address or a full pool declines (no address reply; info `relay proof declined`, reason `relay-address`, `ambiguous-player` or `not-signed-in`, or warn `relay capacity exhausted`). **Adaptive:** NAT always reports the observed endpoint, as without a relay; a known player's lease is kept in reserve so that a failure later can relay it without a new probe. An unknown player or a full pool gets the observed endpoint and no lease (not relayable). |
| 2. Confirmation | the player publishes data (parent or room 42); lobby calls `Confirm(peer, info)` | **Forced:** `Codec.PlayerEndpoint(info)` must name a NAT endpoint at the relay address (or the player's own address, for a confirmed lease or a `NATOwnAddress` codec; or no address, for data that carries only a port) and the player's own lease: bound to its presence, or held for its account and address (then bound to `peer`). A bound lease must be confirmed within 30 s, a held one within 30 minutes. The stored data is rewritten by `Codec.WithPlayerEndpoint` to the relay endpoint; a rejection closes the publishing connection. **Adaptive:** the data is published unchanged; data naming the endpoint the player's lease observed (only its port, for port-only data) confirms that lease (binding a held one). Data naming another endpoint leaves the player direct-only, and data naming the relay address is checked as in forced mode. In both modes older confirmed or held leases of the player are retired (`replaced`); the player's active relayed rooms advertised at a retired port move onto the new lease and are announced again (`RelayedRoom`; info `room relayed`, reason `lease-replaced`), and data the codec reports as naming no endpoint (`ErrNoEndpoint`, XIII's empty self-join data) publishes unchanged. Titles without parent-lobby members are confirmed too, and their host channel receives the data. |
| 3. Room advertisement | lobby room creation (before activation), activation of a launcher-registered room, a room update, or (adaptive) a failed direct attempt; lobby or the relay calls `Room(room)` | Finds the owner's confirmed, live lease, or confirms its pending lease (bound within 30 s, or held within 30 minutes and then bound to the owner's peer) whose port is the room's registered `GamePort` (XIII registers its NAT-reported port: the relay port in forced mode, the observed port in adaptive mode, where the registration confirms the lease even while the room stays direct). If the room is routed: sets `GamePort` to the lease port and `PublicAddress`/`LocalIP` to the relay address, then `Codec.RelayRoom(room, endpoint)` rewrites title records (idempotent; applied after every update). Ownership (`PeerIP`) stays real. Forced: no lease closes the owner's connection for a lobby-created room; a launcher room's activation is refused (info `room activation refused`): the room stays pending and unlisted, a UDP host-channel login gets no reply and leaves the handoff unused so the host can retry, and a TCP lobby-server login closes. Re-activating an already active room only logs `room not relayed`. Adaptive: a direct room is untouched, and a routed room not yet relayed whose owner holds no confirmed lease stays direct (debug `room not relayed`, reason `no-owner-lease`); once relayed, a missing lease is an error as in forced mode. |
| 4. Member events | every lobby push (`MemberEvent(event, viewer)`) and every host-channel notification (`HostEvents(room, events)`, viewer = owner) | For an event `Codec.MemberEvent(channel, event)` recognizes. **Forced:** the viewer's own event, when it holds the confirmed lease its data names, gets `View{Self, Real, Relay}` (187 keeps its real address for its same-NAT comparison); other members get `View{Relay: relay address and their lease port, or 0}`. **Adaptive:** a member the policy routes, found by the confirmed lease its data names (its observed endpoint) or, for an event without player data, its only confirmed lease, is shown with `View{Relay, Real}`, so the codec rewrites its addresses and its player data to the relay endpoint; a member kept direct is shown unchanged, and so is anyone to a guest of the same room that joined it while it was direct; a member's own event is never rewritten. `Codec.ViewMemberEvent` returns the copy. Other events pass unchanged; shared events are never modified. |
| 5. Room moves | a player changes group or room; `MembershipChanged(peer.Key)` | drops the player's open paths and held packets, and the datagrams held before confirmation that it sent (also on a sign-in lease held for it) or that are addressed to it |
| 6. Forwarding | a datagram of at most 2,048 bytes on pool port P from endpoint E | P's lease must be confirmed and its player live; exactly one other confirmed live lease must have endpoint E (the endpoint its NAT proof observed); both players' `Room` must be the same active room of this product, or, for a `LobbyPinger` codec, both outside any room in the same parent lobby (Brothers in Arms' lobby `PERMIT PING`). A datagram from the NAT-proved endpoint of a lease not yet confirmed (a Brothers in Arms member pings the lobby before publishing its data) is held, up to 8 for 5 s (expired ones make room), and forwarded under these rules once the lease is confirmed (debug `relay packet early`); any other unknown source is dropped. 600 packets per second per source (token bucket). Until the reverse path has carried a packet, up to 8 packets are held for 5 s; then they are flushed. The NAT probe opened a path to the discovery server, not to this peer's relay socket, and PCSX2's sockets backend (and filtering NATs) admit the relay source only after a native outbound peer packet, so the initial burst is held until the reverse path opens. A rejected `Confirm` or `Room` closes the connection, as `rod_relay.py` raised `ValueError`. Sent from the source's pool socket to the destination's endpoint. |
| 7. Sweep | every 5 s, and before each NAT proof, confirmation and room advertisement | ends timed-out adaptive attempts, advertises the rooms they flip (below) and forgets expired failures; expires held packets. A lease whose peer is gone is retired (`member-left`) unless its player is still signed in: then it is held for the account and address again, unconfirmed, for up to 30 minutes (`relay lease pending`), so a player that leaves and rejoins the parent lobby (or moves to Earned in Blood's other lobby type) keeps the mapping it proved at sign-in and confirms it with its next operation 42. Held leases are retired when the player has no signed-in connection left (`signed-out`); bound leases unconfirmed after 30 s and held ones after 30 minutes are retired (`unconfirmed`) |

### NAT reply form

A codec may implement `relay.NATViewer` to choose what a forced relay's NAT
address reply tells the client its own endpoint is (adaptive mode always
reports the observed endpoint):

| `NATView` | Reply | Titles |
| --- | --- | --- |
| `NATRelay` (default, no `NATViewer`) | relay address, lease port | `rod` |
| `NATOwnAddress` | the client's own public address, lease port | `bia`, `eib`, `xiii`, `r6` |

`NATOwnAddress` is for a client that compares other members' addresses with
its own NAT result: through the relay every member appears at the relay
address, which with `NATRelay` would equal the client's own. XIII's
`0x00382670` then takes its same-network branch and dials the alternate
address on its own configured port (7777) instead of the advertised relay
port. `Confirm`
accepts the own-address form for the player's lease and stores and
announces the relay endpoint, so other members still see the relay
address. The client's other copies of its NAT result must be records the
relay rewrites (player data, room records); a copy the relay does not
rewrite would name the client's real address with a port its NAT never
mapped, where `NATRelay` would name a reachable relay endpoint. That is why
the default stays `NATRelay`.

### Packet rewriting

The relay forwards datagrams opaquely, except for a codec that implements
`relay.PacketRewriter`: after admission and the rate limit, `RewritePacket(packet,
relay address, member)` may return a rewritten copy, where `member(port)` reports
whether a relay port belongs to a confirmed live player in the sender's room
(so a datagram can only be pointed at a room member's lease). A rewrite is
logged at debug (`relay packet rewritten`). 187 uses it for its host's `0x87`
peer introduction, the one place the game names a peer endpoint inside its own
datagrams: with a single relay address every pair of guests has equal NAT
words, so the host introduces them by their local addresses on port 3658, and
the relay turns that into the relay address and the right lease port
([187](../games/rod/network.md#forced-udp-relay)). No other title implements it.

## Adaptive policy

Adaptive mode is an operator opt-in (`TUBISOFT_<SLUG>_RELAY_MODE=adaptive`);
no title uses it by default. GS titles put one host endpoint in each room
record and never try a second, and the server cannot see a peer connection. Adaptive here is therefore *a
later attempt routed through the relay after a detected failure*: the first
attempt goes direct, and once the lobby shows that it failed, that host's
later attempts are relayed. There is no fallback within an attempt; one
failed join is the price of learning.

What makes this work for titles that run NAT discovery only once per session
is the reserve lease (step 1): every known player's NAT proof leases a pool
port, the reply still names the observed endpoint, and the player's
published data confirms it. When its host fails, the relay advertises the
host's room at the host's lease and shows routed members at theirs; it
forwards to the endpoints those proofs observed. No client probes again.

`relay.Adaptive{ConnectTimeout, Success}` is the title's signal (a positive
timeout; `Config.Validate` refuses zero or an unknown `Success`):

| `Success` | Success | Failure | Titles |
| --- | --- | --- | --- |
| `GameConnectedReport` (default) | the guest's operation 34 (or the room notice carrying it) within `ConnectTimeout` | no report in time, or leaving first | `bia`, `eib` (90 s), `r6` (90 s) |
| `StayedInRoom` | the guest is still in the room after `ConnectTimeout` (a report counts too) | leaving first | `xiii` (60 s), `rod` (30 s) |

The lobby publishes the steps as topics; a relay in adaptive mode subscribes
while it runs (`signals` in the package, `adaptive.go`) and, after each, and
after each sweep, advertises the rooms that just failed:

| Topic | Published when |
| --- | --- |
| `lobby.GuestJoined` | a player other than the owner joins a hosted room (operation 24) |
| `lobby.GameConnected` | a room member's operation 34 is accepted (as a game report or a room notice) |
| `lobby.GuestLeft` | a guest leaves (`left`), moves to another room (`moved`), disconnects (`disconnected`) or its room is removed (`room-removed`) |
| `lobby.RoomRemoved` | a room leaves the registry |

### Attempts

`GuestJoined` opens an attempt for (room, guest), timed by the relay clock.
At most 4,096 attempts are open; a join beyond that is not tracked (warn
`join attempt not tracked`, reason `attempt-capacity`). The verdict:

| Outcome | Condition | Effect |
| --- | --- | --- |
| success | the signal above | debug `direct attempt connected` (`room`, `owner`, `ip`, `guest`, `duration_ms`; reason `stayed` for `StayedInRoom`) |
| failure | no report within `ConnectTimeout` (`GameConnectedReport`, reason `timeout`), or `GuestLeft` with `left`, `moved` or `disconnected` first | info `direct attempt failed` (`room`, `owner`, `ip` = host address, `guest`, `reason`); the failure is recorded and the room is advertised again at once (info `room relayed`, reason `direct-failure`) |
| no verdict | `GuestLeft` with `room-removed`, or `RoomRemoved` (even past the deadline: the removed room's attempts end before timeouts are processed) | debug `direct attempt ended` |

A join first expires due attempts and applies any pending flip, so the new
guest is routed the way the room it is told to dial is. A late report does not
undo a timeout. Timeouts are found by the 5 s sweep
and before every routing decision and signal, so a decision never uses a
stale open attempt. An attempt in a room that was already relayed when the
guest joined is judged the same way but records nothing (info `relayed
attempt failed` helps diagnose guests that cannot reach a relayed host).

A failure is recorded against the room owner's case-folded account and its
public address (`PeerIP`), each for 24 hours from the latest failure. Each
index holds at most 4,096 hosts; when full, expired entries are dropped, then
the soonest-expiring one is evicted. Records live in memory and are lost on
restart.

### Advertising a failed room

After a failure the relay calls `Room(room)` on the still-open room: if its
owner holds a confirmed lease, `GamePort`, the addresses and the title
records name the owner's relay endpoint. It then calls
`Lobby.RelayedRoom(room)`: a members title lists the room again to the parent
members outside it and re-sends its owner's member event (each viewer gets
the relay's view). The next guest's join reads the relayed room (join reply,
GAME_STARTED), and the host and the guest see each other at their leases
(step 4). Guests already in the room joined it while it was direct: the
policy keeps them direct (they are not routed, and nobody is rewritten for
them), so their established connections are left alone. The room record
itself is shared, though: a later room update sent to them names the relay
endpoint, and a guest that reconnected would go through the relay (its lease
is confirmed, so that works). A guest kept direct that has not yet sent its
player data (XIII operation 42) when the room flips gets the relay endpoint in
GAME_STARTED while its host was told its direct endpoint; a per-guest room view
is not implemented yet.

A failed room left direct because its owner had no confirmed lease is relayed
when the owner confirms one (info `room relayed`, reason `direct-failure`); the
flip is announced only after the rewrite succeeds.

### Decisions

| Call | Relayed when |
| --- | --- |
| `RouteRoom(room)` (room advertisement) | the room is already relayed (it stays relayed for its lifetime, past the record's expiry), or its owner's account or address has an unexpired failure |
| `RoutePlayer(peer)` (member events) | the player is in a relayed room and did not join it while it was direct; or, outside a room or in its own room, its account or address has an unexpired failure |

The address key lets a new account on the same connection benefit; the
account key follows the player to another connection. Under carrier-grade
NAT the address is shared, so every host behind it is relayed after one
failure, which is usually what such hosts need.

### Adaptive limits

- One failed attempt per host (per 24 h) is the cost; the guest that
  failed is not retried by the server.
- The signal cannot tell which side failed: a failure is charged to the host,
  the only side whose advertisement the relay can change.
- A player can be relayed only if its published data (or XIII's registered
  port) names the endpoint its NAT proof observed. A title that publishes a
  fixed or LAN port instead stays direct-only for that player.
- `StayedInRoom` wrongly records success for a guest that fails but stays in
  the room past the timeout (a client that waits on an error screen). A
  retail XIII test hit this: the failing guest stayed 64 s, past the 60 s
  timeout, so adaptive mode never relayed the host. This is why adaptive is
  opt-in and forced relay the default.
- Adaptive recovery is unverified on real networks: covered by unit tests
  with a fake clock and synthetic topic events, an end-to-end test with a neutral codec over
  loopback UDP (`internal/service/relay/fallback_test.go`), and a loopback test
  for XIII, R6, Brothers in Arms and 187 (first join direct, failure by an early
  leave, next join relayed with UDP both ways, no second NAT probe). Earned in
  Blood shares Brothers in Arms' relay codec and adaptive signal, but its socket
  tests cover forced relay only.

## Limits

- **Anonymous NAT lookups and shared addresses.** A lookup without a
  username (XIII) reserves a lease held for the observed address, one per
  game endpoint (at most 8 unclaimed per address), and the account there that
  publishes the lease port claims it (registration or player data), so
  several consoles behind one public address are all relayed. Until it is
  claimed, any account signed in from that address could claim it; once
  claimed it is that account's.
- Forwarding requires the source endpoint the NAT proof observed, so a player
  behind destination-dependent (symmetric) NAT, whose game socket maps to a
  different external port toward the relay, cannot be relayed. Native
  datagrams carry nothing that could authenticate a new mapping, and matching
  on source IP alone is unsafe behind shared addresses.
- Every known player holds a pool port while signed in (pools hold up to 128
  ports per title); beyond that, players get no lease and cannot be relayed
  (forced mode declines their proof: `relay capacity exhausted`).
- Adaptive mode has limits of its own ([adaptive limits](#adaptive-limits)).

## Configuration

`internal/app` reads, for every enabled title (XIII included):

| Setting | Default | Effect |
| --- | --- | --- |
| `TUBISOFT_<SLUG>_RELAY_MODE` | unset: `relay` (forced) for a peer-hosted title | `relay`, `adaptive` (opt-in, titles that declare `Adaptive`) or `direct` (LAN testing); empty counts as unset |
| `TUBISOFT_<SLUG>_RELAY_FIRST_PORT`, `_LAST_PORT` | `game.Info.RelayPool` ([ports](../ports.md): `32000 + 100n` to `+99`) | the title's pool: 2 to 128 unprivileged ports, overlapping no other pool, game port, HTTP or results port; part of `ReservedPorts` |
| `TUBISOFT_RELAY_ADVERTISE_IP` | `TUBISOFT_ADVERTISE_IP` | the relay address put in records; must be a reachable unicast IPv4 when a relay runs, and should differ from players' public addresses |
| `TUBISOFT_RELAY_BIND_IP` | `TUBISOFT_BIND_IP` | pool socket address |

`internal/server` resolves the mode, validates `relay.Config`, binds the
whole pool before serving, attaches the relay to the lobby and the host
channel (`title.Runtime.AttachRelay`) and passes `Observe` to NAT. An operator
running players on the same public address as the relay needs a separate
relay IP alias.

## Title codec

`relay.Codec` (no `Base`); `relay.Channel` is `LobbyChannel` or `HostChannel`:

| Hook | Used for |
| --- | --- |
| `PlayerEndpoint(info)` | decodes published player data into `Endpoint{NAT, Address, Port}` (`Address` invalid when the data names only a port); `ErrNoEndpoint` publishes it unchanged, another error rejects it |
| `WithPlayerEndpoint(info, endpoint)` | copy of valid player data naming address and port |
| `RelayRoom(room, host)` | rewrites title room records (session data, extra data) so guests dial `host`; idempotent; an error rejects the room |
| `MemberEvent(channel, event)` | reads an event naming a member's endpoint: name and player data; `ok=false` leaves it alone |
| `ViewMemberEvent(channel, event, view)` | copy of a recognized event as one viewer sees it (`View.Self`, `View.Real`, `View.Relay`) |
| `RewritePacket(packet, relay, member)` (optional, `PacketRewriter`) | rewritten copy of a forwarded datagram, or nil (see [Packet rewriting](#packet-rewriting)) |
| `LobbyPings()` (optional, `LobbyPinger`) | true when players ping each other in the parent lobby: the relay then forwards between two members of one parent lobby who are outside any room, as well as within a room. `bia`, `eib` |
| `OwnerSeesRealAddress()` (optional, `OwnerViewer`) | true when the room owner must see its own relayed room at its real address with its lease port (no relay address in fields 18 and 19, its real endpoint in the session data through `RelayRoom`); the lobby uses `Relay.OwnerRoom(room)` for the record it sends the owner with its self-join and creation listing; others always see the relay. `r6` |

Lobby codecs read the host address guests dial with `Room.HostAddress()` and
`Room.HostLocalAddress()` (the relay's when `Room.Relayed()`), not `PeerIP`.

## Collaborators

| Direction | What |
| --- | --- |
| needs (`relay.Lobby`) | `RelayPeers()`, `ActiveRoom(id)`, `SignedIn(address, account)`, `SignedInAccounts(address)` (anonymous lookups), `RelayedRoom(room)`; NAT's `Request` type |
| provides | implements `lobby.Relay` (`MemberEvent`, `MembershipChanged`, `Confirm`, `Room`) and `hostchannel.Relay` (`HostEvents`); `Observe` is a `nat.Mapper` |
| events | in adaptive mode, subscribes to `lobby.GuestJoined`, `lobby.GameConnected`, `lobby.GuestLeft`, `lobby.RoomRemoved` while running |
| state | pool writers, leases in allocation order (bound to a peer, or held for a signed-in account and address), reuse deadlines, open paths, held packets |
| close hook | none on sessions; `Close` (on shutdown) stops forwarding, closes the sockets and forgets every lease |

## Titles using it

Every peer-hosted title defaults to forced relay; the `Adaptive` signal in
the Connectivity column is what an operator's `adaptive` opt-in uses.

| Title | Connectivity | Evidence |
| --- | --- | --- |
| `rod` | `Relay: RelayCodec{}, Adaptive: StayedInRoom 30 s` (NAT probe on each parent join): 12-byte player data (NAT flag, host-order IPv4 at +4, port at +8), 36-byte session settings, member event 50 | [UDP relay](../games/rod/network.md#forced-udp-relay) |
| `gr2` | `Dedicated` | [GR2 workers](../games/gr2/workers.md) |
| `xiii` | `Relay: RelayCodec{}, Adaptive: StayedInRoom 60 s` (anonymous NAT lookups, `NATAnonymous`; `NATOwnAddress` for `0x00382670`'s same-network branch; adaptive did not recover in a retail test): 4-byte port player data (no address), the registration description's `:port`, host-channel events 50 (both addresses) and 66 (port); the host's lease is confirmed by its registered game port | [connectivity](../games/xiii/network-protocol.md#connectivity) |
| `r6` | `Relay: RelayCodec{}, Adaptive: GameConnectedReport 90 s` (NAT discovery once per sign-in, held until operation 42; `NATOwnAddress`): 24-byte player record (IPv4 at +0, little-endian port at +4), 84-byte game data (host endpoint at +0x4c/+0x50), member event 50 (both addresses and the record) | [connectivity](../games/r6/network.md#connectivity) |
| `bia`, `eib` | `Relay: bia.RelayCodec{}, Adaptive: GameConnectedReport 90 s` (NAT discovery once per sign-in, held until operation 42; `NATOwnAddress` for `0x0052b2c0`'s own-address rule): 12-byte player record (host-order IPv4 at +0, port at +4), 0x50-byte session info (host endpoint at +4/+8), member event 50 (both addresses and the record) | [BiA connectivity](../games/bia/network.md#connectivity), [EiB](../games/eib/network.md#connectivity) |

## Tests

`relay`: black-box suites in `tests/service/relay`, in-package tests of the
engine (187 codec and a title-neutral codec with rooms of more than two
players; sign-in proofs, held leases and the own-address reply with a fake
clock in `signin_test.go`; the adaptive policy with a fake clock in
`adaptive_test.go` and its end-to-end fallback in `fallback_test.go`) in
`internal/service/relay`, each title's forced and adaptive loopback suites
(`tests/games/<slug>/relay_socket_test.go`; XIII's
`TestForcedRelayRefusesARoomWithoutTheOwnersLease` covers a refused launcher
activation and the retry), the lobby's hook points in
`tests/service/lobby/relay_test.go`, the contract in `tests/title` and
startup modes in `tests/server`.

```sh
scripts/go test ./tests/service/relay/... ./internal/service/relay/... ./tests/title/... ./tests/server/...
```
