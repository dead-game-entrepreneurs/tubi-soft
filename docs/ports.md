# Ports and packet identification

Tubisoft keeps every listener in two fixed blocks so it can share a host (or sit
behind a router) with other revival servers. Configuration validation rejects
overlaps inside Tubisoft; this page keeps it clear of the operator's other
services.

## Layout

| Range | Protocol | Use |
| --- | --- | --- |
| 30000-30099 | TCP and UDP | per-title control blocks, 10 ports per title |
| 32000-32599 | UDP | per-title relay pools, 100 ports per title |
| 18080 | TCP, loopback by default | GSConnect bootstrap (`/gsinit.php`, `/healthz`, and the public [stats document](stats-api.md) `/api/v1/stats`, which the proxy does not forward), behind the HTTP proxy that owns port 80. This is the Compose default; the binary alone defaults to 8080 (`TUBISOFT_HTTP_PORT`) |
| 8081 | TCP, loopback only | optional private results API |
| 55440 | TCP, loopback only | Bundled PostgreSQL (Compose `postgres` profile, `TUBISOFT_PG_PORT`); absent with an [external PostgreSQL](deployment.md#using-an-external-postgresql) |

Each title has a slot `n`; its control block starts at `30000 + 10n` and its relay
pool at `32000 + 100n`:

| Slot | Title | +0 router TCP / host-channel UDP | +1 launcher TCP | +2 NAT UDP | +3 chat TCP | Relay pool UDP |
| --- | --- | --- | --- | --- | --- | --- |
| 0 | `xiii` | 30000 | 30001 | 30002 | — | 32000-32099 |
| 1 | `gr2` | 30010 | 30011 | 30012 | — | dedicated servers, no relay (32100-32199 reserved) |
| 2 | `r6` | 30020 | 30021 | 30022 | — | 32200-32299 |
| 3 | `bia` | 30030 | 30031 | 30032 | — | 32300-32399 |
| 4 | `rod` | 30040 | 30041 | 30042 | — | 32400-32499 |
| 5 | `eib` | 30050 | 30051 | 30052 | 30053 | 32500-32599 |

Offsets +4 to +9 of each control block are reserved for future per-title
listeners. A new title takes the next free slot; both blocks grow upward
(control up to 30099, relay pools up to 32999 for slots 0-9).

Every port can be overridden (`TUBISOFT_<SLUG>_ROUTER_PORT`,
`TUBISOFT_<SLUG>_RELAY_FIRST_PORT`/`_LAST_PORT`, and so on; XIII keeps its
historical un-prefixed names for its control ports, while relay settings are
slug-prefixed for every title, `TUBISOFT_XIII_RELAY_*` included), but
defaults should follow this table so operators and routers can rely on it. A
title declares its default pool in `game.Info.RelayPool` next to
`DefaultPorts`; configuration rejects pools that overlap each other, a game
port, the HTTP port or the results port. Relay pools are bound only for titles
whose relay runs (see [the relay](services/relay.md) for modes).

## Other services on the same host

Known neighbours from the operator's other projects (defaults): quetzal uses
UDP ports between 30060 and 30927 (title ports and relay pools), angelware 3074,
3075, 2273-2274 and a relay pool at 20000-20199, rei-nation 3658-3659, 9999 and
18040-18073 with a relay pool at 20000-20255, frankie-dettori 31200. None of
these fall in Tubisoft's blocks, except that quetzal's title ports interleave
with 30000-30099 numerically without overlapping the slots above. When two
services must share an IP and a port, put a router in front (below) or give each
its own address.

## Telling Tubisoft's traffic apart

| Traffic | Where | How to recognize it |
| --- | --- | --- |
| GS control | TCP control ports | every frame starts with a 6-byte header: a 24-bit big-endian length (6 to 65535 for these titles) including the header, a property/priority byte whose top two bits are 0 (XOR body) or 2 (Blowfish body), a message type, and a sender/receiver nibble byte |
| Reliable-UDP host channel and NAT discovery | UDP +0 and +2 | a 12-byte header (checksum, signature, size, flags, segment, ack) with the fixed IDENT flag bits, small sequence numbers and a payload of whole GS frames. The checksum is seeded per session (the seed travels in the SYN), so a single datagram can only be checked structurally; `internal/protocol/srp` implements the format |
| GSConnect | TCP 18080 | plain HTTP `GET /gsinit.php?dp=<PRODUCT>` |
| Chat (Earned in Blood) | TCP +3 | Blowfish-framed IRC lines (`internal/service/chat`) |
| Relayed gameplay | UDP relay pools | the game's own peer protocol, opaque to Tubisoft: route it by port |

`internal/protocol/classify` exposes these checks for a router or capture tool:
`GSControl(prefix)` for the start of a TCP stream, `HostChannel(datagram)` for
the reliable-UDP/NAT format, and `HostChannelWithSeed` for tools that saw the
session's SYN and can verify the checksum. A header-only TCP prefix is weak
evidence against other binary protocols (about one random prefix in a thousand
passes); passing the whole first frame, or giving GS control its own ports as
above, removes that. Relayed gameplay can only be routed by port, which is why
relay pools have their own block.
