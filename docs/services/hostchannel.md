# Host channel

Package `internal/service/hostchannel`. Index: [services](README.md).

## Role

The original Game Service gave a hosting client a reliable UDP channel to the
server (the GS "SRP" transport) alongside its TCP sessions: the host logged its
room in over UDP, sent host operations, and received member notifications so
it could open peer connections. Tubisoft serves that channel on the title's
router port, UDP (the Python service's `srp_probe.py`), with the datagram layer
in `internal/protocol/srp`. It is experimental and only XIII uses its
operations, but every runtime binds the socket, as every Python runtime did.

## Datagram flow

The receive loop, retry timer (1 s) and cleanup timer (30 s) take
`Runtime.Mu` themselves.

| Datagram | Taken when | Behavior |
| --- | --- | --- |
| any, from a peer without a session | the router has an unexpired handoff for the source IP (`AnyFor`) | otherwise dropped silently |
| shorter than the SRP header or over 2,048 bytes, or a declared size larger than the packet | | ignored |
| SYN | layout matches `srp.SynReply` | SYN-ACK sent; a new session with the client's signature and seed. A repeated SYN with the same signature and seed as the peer's logged-in session gets the SYN-ACK again and keeps that session (debug `host handshake repeated`); one with a different signature or seed first ends that session (reason `new-handshake`, removing its room) and then opens the new one |
| ACK flag | session exists | drops the acknowledged pending notification |
| FIN | session exists | pure ACK, then the session ends and its room is removed |
| empty data segment, no ACK flag | session exists | pure ACK (`0xffff` sequence, the peer's segment as ack) |
| a retransmitted segment (same as the last answered) | | the cached reply is resent |
| GS `d2` `[user, decimal room ID]` (property 0) | the router has an unexpired handoff for this IP and user, the session is not bound to a different room, and `Rooms.Activate(id, owner, ip)` returns the room | consumes the handoff, binds the session to the room and ends the room's other host sessions without removing the room (`host session ended`, reason `replaced`: the host logged in again from a new UDP port on the same IP); reply `26 ["210", ["1", room ID]]` with sender and receiver swapped. A repeated login for the bound room (with a fresh handoff) is answered the same way. A refused activation (not the owner, or a forced relay without the owner's lease) or a login for a different room than the bound one (`host login rejected`, reason `room-change`: FIN, expiry and shutdown release only the bound room) gets no reply and leaves the handoff unused, so the host can retry the activation or log in for that room from another session |
| GS `d1` | the session has a room of this product | `Codec.HostOperation(room, fields)`; nil means unsupported (logged, no reply); otherwise the fields go back as a `26` reply |
| other GS messages | | ignored |

Replies use the session's next data sequence and acknowledge the request's
segment. A rejected login gets no reply (`host login rejected` at info, reason
`no-handoff`, `room-change` or `not-room-owner`). A message that fails to
decode or that the codec rejects is logged at debug (`host message rejected`).
Sessions idle for 900 s end (removing their room); cleanup also expires pending lobby registrations.

### Notifications

`NotifyHost(room, events)` frames each event as a `d1` push (module 2 to 4),
concatenates them into one segment of at most 536 bytes (no fragmentation) and
sends it to the room's host session. It is resent every second until ACKed,
at most 8 attempts. A segment whose sequence slot is still pending is not
sent. The lobby reaches it through `lobby.HostChannel`:

| Method | Called by the lobby when | Behavior |
| --- | --- | --- |
| `MemberInfo(room, user, ip, info, isNew)` | a guest (not the owner, not a dedicated room, title without `Members`) sends room player data | never for the owner's own data; `Codec.PlayerPort(info)` then `Codec.MemberEvents(...)`; returns whether the host was notified. A codec error closes the guest's TCP connection. |
| `MemberLeft(room, user)` | a guest the host was told about leaves or disconnects | `Codec.MemberLeft(user)` sent as one notification; errors are logged |

## Configuration

No options. The socket is the title's router port
(`TUBISOFT_ROUTER_PORT` for XIII, `TUBISOFT_<SLUG>_ROUTER_PORT` otherwise) on
`TUBISOFT_BIND_IP`. A title chooses only its codec through
`title.Services.HostChannel`.

## Title codec

`hostchannel.Codec` (no `Base`):

| Hook | Used for |
| --- | --- |
| `HostOperation(room, fields)` | answers a host's `d1` for its room; nil fields: unsupported, no reply |
| `MemberEvents(room, user, ip, info, isNew)` | events telling the host about a guest's player data |
| `MemberLeft(user)` | the event for a departed guest |
| `PlayerPort(info)` | reads the guest's game port from its data (validation and logs) |

A nil `HostChannel` in `title.Services` installs a codec whose four hooks all
return `game.ErrUnsupported`. A title without a lobby gets a room registry that
activates nothing, so every host login is refused.

## Collaborators

| Direction | What |
| --- | --- |
| needs (`Handoffs`) | router handoffs: `AnyFor`, `Valid`, `Take` |
| needs (`Rooms`) | lobby: `Activate`, `Remove`, `ActiveRoom`, `ExpirePending` |
| provides | implements `lobby.HostChannel` (attached only when the title supplies a codec); `NotifyHost` |
| attaches (optional) | `Relay` (`HostEvents(room, events)`): every notification passes through it before it is sent, so a relayed guest appears to the host at its relay endpoint ([relay](relay.md)) |
| subscribes | `lobby.RoomRemoved` while serving: drops the sessions of a room closed through its TCP owner |
| state | UDP sessions by peer address and port (signature, seed, sequences, cached reply, pending notifications, room), guarded by `Runtime.Mu` |
| close hook | none on TCP sessions; when `Serve` returns, every host session ends and its room is removed |

## Titles using it

| Title | Codec | Evidence |
| --- | --- | --- |
| `xiii` | `HostCodec`: operations 17 (decimal state), 45, 31 (`1024` and up to 16 KiB of additional info, stored on the room) answered as `[subtype, [room ID]]`; member events 50 (new guest) and 66 (guest data); leave 51; `PlayerPort` is a 4-byte LE port | [reliable UDP empty segments](../games/xiii/network-protocol.md#reliable-udp-empty-segments), [host-side peer opening](../games/xiii/network-protocol.md#host-side-peer-opening) |
| `gr2`, `r6`, `bia`, `eib`, `rod` | none (unsupported codec; socket still bound) | |

## Tests

`hostchannel`: black-box suites in `tests/service/hostchannel` and in-package unit tests of internals in `internal/service/hostchannel`.

```sh
scripts/go test ./tests/service/hostchannel/... ./internal/service/hostchannel/...
```
