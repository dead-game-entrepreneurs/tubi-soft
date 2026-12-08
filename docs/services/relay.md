# Relay

Package `internal/service/relay`. Index: [services](README.md).

## Role

The original Game Service had no forced relay: peers connected directly after
NAT discovery. Tubisoft adds an **optional, opt-in** relay (generalized from
the Python service's `rod_relay.py`) for players who cannot reach each other.
It is opaque UDP forwarding for authenticated room members: each socket of a
port pool stands for one player to the others. A player's mapping is proved
through a [NAT](nat.md) token and then confirmed on that player's signed-in
[lobby](lobby.md) connection. Native game datagrams are never decoded or
rewritten; the title's codec reads and rewrites only the GS records that name
endpoints.

## Flow

All relay state is guarded by `Runtime.Mu`. The lobby calls in with it held;
`Observe` (from NAT), the receive loops and the sweep take it themselves.

| Step | Trigger | Behavior |
| --- | --- | --- |
| 1. NAT proof | a NAT game-socket probe; NAT calls `Observe(request, observed)` as its mapper | Declines unless the request's product and SDK version are the runtime's, exactly one parent-lobby member has the observed IP and the request's username, and the observed IP is not the relay's own address. Reuses that member's lease for the same endpoint, else leases the first free pool port (not leased, past its 5 s reuse delay). NAT then reports relay address and leased port as the client's endpoint. A full pool declines. |
| 2. Confirmation | the player publishes data (parent 42 or room 42); lobby calls `Confirm(member, info)` | `Codec.PlayerEndpoint(info)` must name a NAT endpoint at the relay address (or, once confirmed, the member's own address) and the member's own live lease, unconfirmed leases within 30 s. Older confirmed leases of the member are retired. The stored data is rewritten to the relay address. A rejection closes the publishing connection. |
| 3. Room advertisement | lobby room creation (before activation) or a room update; lobby calls `Room(room)` | Finds the owner's confirmed, live lease; `Codec.WithRoomPort` rewrites the session data's port; `GamePort` becomes the lease port and `PublicAddress`/`LocalIP` the relay address. Ownership (`PeerIP`) stays real. No lease closes the owner's connection. |
| 4. Member events | every lobby push; `MemberEvent(event, viewer)` | The viewer's own member event keeps its real address (187's same-NAT comparison) with the relay port; other members' events are rewritten to the relay address. Events the codec does not recognize pass unchanged. |
| 5. Group moves | a member changes group; `MembershipChanged(member)` | drops the member's open paths and held packets |
| 6. Forwarding | a datagram of at most 2,048 bytes on pool port P from endpoint E | P's lease must be confirmed and its member live; exactly one other confirmed live lease must have endpoint E; both members must be in the same active room of this product and recorded as its members. 600 packets per second per source (token bucket). Until the reverse path has carried a packet, up to 8 packets are held for 5 s; then they are flushed. Sent from the source's pool socket to the destination's endpoint. |
| 7. Sweep | every 5 s | expires held packets; retires leases of departed members and leases unconfirmed after 30 s |

## Configuration

`LoadConfig(getenv, prefix, advertiseIP, enabled, reserved)` reads, for a
title's prefix (187: `TUBISOFT_ROD_RELAY`):

| Setting | Default | Effect |
| --- | --- | --- |
| `<prefix>_MODE` | `direct` | `direct` disables the relay; `relay` enables it; anything else is an error |
| `<prefix>_BIND_IP` | `TUBISOFT_BIND_IP`, then `0.0.0.0` | pool socket address |
| `<prefix>_ADVERTISE_IP` | `TUBISOFT_ADVERTISE_IP` | the relay address put in records; must be a reachable unicast IPv4 and should differ from players' public addresses |
| `<prefix>_FIRST_PORT` | 30400 | first pool port |
| `<prefix>_LAST_PORT` | 30431 | last pool port; the pool holds 2 to 128 unprivileged ports and may not overlap any configured service port |

`internal/server` creates the relay when the title supplies a
`title.RelaySpec` and the mode is `relay`; it requires the lobby, binds the
whole pool before serving, attaches it to the lobby and passes `Observe` to
NAT. In mode `relay` an operator running players on the same public address as
the relay needs a separate relay IP alias.

## Title codec

`relay.Codec` (no `Base`):

| Hook | Used for |
| --- | --- |
| `PlayerEndpoint(info)` | decodes published player data into `Endpoint{NAT, Address, Port}`; an error rejects it |
| `WithPlayerAddress(info, address)` | copy of valid player data naming `address` |
| `WithRoomPort(info, port)` | copy of a room's session data advertising the owner's lease port; an error rejects the room |
| `MemberEvent(event)` | reads a member-joined lobby event: name and player data; `ok=false` leaves it alone |
| `SelfMemberEvent(event, info)` | copy of a member event carrying `info` |
| `RelayedMemberEvent(event, address)` | copy of a member event whose addresses are the relay address |

## Collaborators

| Direction | What |
| --- | --- |
| needs (`relay.Lobby`) | `LobbyMembers()`, `ActiveRoom(id)`; NAT's `Request` type |
| provides | implements `lobby.Relay` (`MemberEvent`, `MembershipChanged`, `Confirm`, `Room`); `Observe` is a `nat.Mapper` |
| events | none; liveness is read from `LobbyMembers()` |
| state | pool writers, leases in allocation order, reuse deadlines, open paths, held packets |
| close hook | none on sessions; `Close` (on shutdown) stops forwarding, closes the sockets and forgets every lease |

## Titles using it

| Title | Spec | Evidence |
| --- | --- | --- |
| `rod` | `RelaySpec{Prefix: "TUBISOFT_ROD_RELAY", Codec: RelayCodec{}}`: 12-byte player data (NAT flag, host-order IPv4 at +4, port at +8), 36-byte session settings, member event 50 | [optional forced UDP relay](../games/rod/network.md#optional-forced-udp-relay) |
| others | not offered | |

## Tests

`internal/service/relay/relay_test.go` (config, leases, confirmation, room
advertisement, event rewriting, forwarding rules) and `socket_test.go` (real
UDP sockets); `export_test.go` exposes internals to them. 187's codec has its
own tests in `internal/games/rod`:

```sh
scripts/go test ./internal/service/relay/...
```
