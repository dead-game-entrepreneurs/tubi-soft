# NAT

Package `internal/service/nat`. Index: [services](README.md).

## Role

The ubi-gs wiki's **NAT** server tells a client the public endpoint of its
game socket so peers can reach it. Tubisoft serves NAT discovery on the
title's NAT UDP port (the Python service's `nat.py`). The client asks for a
token over a reliable SRP control session, sends the token from its real game
socket, and receives the observed source endpoint back on the control
session. Only observed endpoints are reported; this is not a relay (the
[relay](relay.md) can substitute its own endpoint through a mapper). Every
title has it.

## Datagram flow

Only IPv4 peers inside `Options.Allowed` are served; anything else is dropped.
The service has its own lock and never touches the game runtime's state
itself.

| Datagram | Behavior |
| --- | --- |
| exactly 4 bytes (a game-socket probe) | must match a live token whose control session is from the same IP (else logged as unmatched). The probe is echoed back to the game socket (keeps its mapping open). The first time, the observed endpoint (or the mapper's replacement) becomes the address reply, subtype `3`, sent on the control session until ACKed. A mapper that declines sends nothing. |
| SRP without the IDENT flags, shorter than the header, over 2,048 bytes, or with a size larger than the packet | dropped |
| FIN | the control session and its tokens are removed |
| SYN | a new control session (replacing any from that endpoint) and a SYN-ACK; at most 256 sessions |
| ACK flag | marks a port or address reply with that sequence acknowledged |
| empty data segment without ACK | pure ACK |
| a segment already answered | its replies are resent |
| GS `dd` lookup `["1", [id, username, product, sdk]]`, or with `Anonymous` `["1", [id, product, sdk, version]]` (no username; XIII, observed `[id, "XIIIPS2US", "XIIIPS21.0", "1.0"]`) (property 0; ID decimal up to 255; strings up to 132 bytes) | a fresh 4-byte token; the port reply, subtype `2`, carries the token as a big-endian u32 and the NAT port, sent until ACKed (or until a matching probe proves it was received) |

Replies are GS `dd` messages `[subtype, [id, address (decimal u32), port]]` in
an SRP data segment acknowledging the request, with sender and receiver
swapped. Retries: every 1 s, at most 10 per reply; a control session idle for
300 s is removed (checked every 30 s). A repeated request ID replaces the
earlier token.

### Address byte order

The address is the IPv4 octets read as a 32-bit word:

| `BigEndian` | Word for 203.0.113.7 | Titles |
| --- | --- | --- |
| false | first octet in the low byte (XIII compares the native `s_addr`) | `xiii`, `gr2`, `r6` |
| true | first octet in the high byte (a host-order word) | `bia`, `eib`, `rod` |

## Configuration

`nat.Options`, built by `internal/server`:

| Field | Source | Effect |
| --- | --- | --- |
| `Allowed []netip.Prefix` | `TUBISOFT_ALLOWED_CIDRS` (default `0.0.0.0/0`) | peers served |
| `BigEndian bool` | `title.Services.NATBigEndian` | address word order above |
| `Anonymous bool` | `title.Services.NATAnonymous` (`xiii`) | lookups use the anonymous layout above; the mapper sees an empty `Request.Username` |
| `Mapper Mapper` | the title's relay, when its mode is `relay` (the default for peer-hosted titles) or `adaptive` | replaces the observed endpoint (a forced relay's lease; an adaptive relay always returns it unchanged and keeps a lease in reserve), or declines: no address reply |

The socket is the title's NAT port (`TUBISOFT_NAT_PORT` for XIII,
`TUBISOFT_<SLUG>_NAT_PORT` otherwise) on `TUBISOFT_BIND_IP`; GSConnect
advertises it.

## Title codec

None: a title chooses only the byte order (`NATBigEndian`) and the lookup
layout (`NATAnonymous`). The lobby's
`Base.BigEndianAddresses` should agree, since player data carries the same
word.

`Mapper` is `func(Request, observed netip.AddrPort) (netip.AddrPort, bool)`,
where `Request` is the control peer, ID, username (empty for an anonymous
lookup), product and SDK version from the lookup. It is called with the NAT service's lock held; it may take the
game runtime's `Mu` but must not call back into the NAT service.

## Collaborators

| Direction | What |
| --- | --- |
| needs | an optional `Mapper` ([relay](relay.md) `Observe`) |
| provides | nothing to other services |
| events | none |
| state | control sessions by endpoint and tokens, under the service's own mutex; cleared when `Serve` returns |
| close hook | none (no TCP sessions) |

## Titles using it

Every title gets a NAT service.

| Title | Options | Evidence |
| --- | --- | --- |
| `xiii` | little-endian word | [XIII NAT observations](../games/xiii/network-protocol.md#nat-observations) |
| `gr2` | little-endian word | [GR2 NAT and gameplay](../games/gr2/network.md#nat-and-gameplay) |
| `r6` | little-endian word; relay mapper when the relay is on | [R6 connectivity](../games/r6/network.md#connectivity) |
| `rod` | `NATBigEndian`; relay mapper when the relay is on | [187 session data and NAT](../games/rod/network.md#session-data-nat-and-gameplay-endpoints) |
| `bia`, `eib` | `NATBigEndian` (lobby codec `BigEndianAddresses` to match) | [BiA NAT byte order](../games/bia/network.md#nat-address-byte-order-retail-run-7) |

## Tests

`nat`: in-package unit tests of internals in `internal/service/nat`.

```sh
scripts/go test ./internal/service/nat/...
```
