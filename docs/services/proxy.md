# Proxy

Package `internal/service/proxy`. Index: [services](README.md).

## Role

In the ubi-gs wiki the **Proxy** fronts persistent data services such as
ladders: a signed-in client looks a service up in a directory, selects it, and
then talks to it through a proxy connection that is addressed by GS module IDs
(sender 8, receiver 11) rather than by a separate protocol. Tubisoft answers
the directory on the authenticated wait connection and serves the proxy route
on the router's own listener (the directory advertises the router address).
The only service any title uses is `ladderquery`; the query answer is a
title-built ranking table. No credentials, peer addresses, tickets or query
contents are persisted.

## Messages it owns

Registered first, before the [router](router.md); everything it does not own it
passes on. The **proxy route** is a message whose header has sender 8 and
receiver 11, in a title with at least one service name; without service names
the route does not exist and those messages go to the router.

The client's sequence is: directory lookup and selection on the wait
connection, then on a new connection a proxy login and redirect, then on a
connection to the redirect address the ticket and ranking queries with
heartbeats (a connection that already holds a proxy login cannot redeem a
ticket).

| Type | Taken when | Reply | Closes when |
| --- | --- | --- | --- |
| `cc` directory | plain, non-empty, on a wait connection (`Session.User` set) and **not** the proxy route | see the directory table below | malformed or unsupported request; login-authorization capacity reached |
| `66` proxy login | plain, proxy route, this connection has no proxy account and no `Session.User`, body is `[username, version]` | `26 [bin 66, []]`; records the proxy account | throttled; no matching authorization for this IP, account and SDK version (single use) |
| `5d` redirect | plain, proxy route, empty, after a proxy login, before a ticket | `26 [bin 5d, [ticket, WaitHost, WaitPort]]`; the ticket is 14 URL-safe base64 characters (GR2's 16-byte buffer) | ticket capacity reached |
| `4d` ticket | plain, proxy route, no proxy account and no `Session.User`, one string | `26 [bin 4d, []]`; the connection is ready | ticket unknown, expired, or issued to another IP (single use) |
| `3a` heartbeat | plain, proxy route, empty, ready | empty reply of the same type | never |
| `cc` ranking query | plain, non-empty, proxy route, ready | same type: `[op, transport id, ["38", [table...]]]` | envelope invalid; `Options.Rankings` nil (unsupported) or returns an error |

A `4d` that is not on the route, or arrives on a wait connection, falls through
to the router's wait-module login; the same holds for `5d` and `3a`.

### Directory requests (`cc` on the wait connection)

Each wait connection has its own `Directory`.

| Request | Reply |
| --- | --- |
| `["1", [service, "0", "0"]]` with `service` in `Options.Services` (lookup) | `["38", ["1", [service, "0", "0", [["1", WaitHost, WaitPort]]]]]`; marks the service advertised |
| `["2", ["1"]]` after a lookup (selection; the operation is matched by number, so `"02"` counts) | `["38", ["2", ["1"]]]`; then authorizes one proxy login for this IP, account and `Options.SDKVersion` (120 s) |
| `[["3"\|"4", "1"]]` after a lookup (the client's socket-result report) | no reply |
| anything else | error: the connection closes |

### Ranking query envelope

`QueryReply` checks `[operation, transport id, [query...]]`: the operation must
be 0x501 (decimal string `1281`), the transport ID a 32-bit decimal, the third
field a list. Only then is `Options.Rankings(ctx, query items, proxy account)`
called, with the state lock released. The reply keeps the client's operation
and transport ID and wraps the table as `["38", [table...]]`.

### Tickets and authorizations

`Handoffs` (separate from the router's) holds single-use, IP-bound tickets and
login authorizations: lifetime 120 s, at most 4,096 of both together. They
never infer an account from an IP.

## Configuration

`proxy.Options`:

| Field | Effect |
| --- | --- |
| `Services []string` | directory service names (`ladderquery`); empty disables the proxy route |
| `SDKVersion string` | the version a proxy login must present (the title's SDK version) |
| `Rankings func(ctx, fields, username) ([]gs.Value, error)` | builds the ranking table from the query list's items; nil leaves ranking queries unsupported (close) |

No environment settings of its own. A title can read
`TUBISOFT_NATIVE_RANKINGS=1` through `title.Env.Rankings` to answer from the
[shared ladder](ladder.md).

## Title codec

No interface or `Base`: `Rankings` is a function. The package also exports
helpers titles use: `Unsigned`/`UnsignedValue` (bounded decimal parsing),
`AccountStatistics` and the `RankingStore` interface for a native ranking
store.

## Collaborators

| Direction | What |
| --- | --- |
| needs | `Runtime.WaitHost`/`WaitPort` (advertised address), `Runtime.Access` (throttling) |
| provides | `Handoffs()` (tests) |
| per-session state | proxy account, ready flag and the connection's `Directory` (`service.State` key `proxy`) |
| events | none |
| close hook | none |

## Titles using it

| Title | Options | Evidence |
| --- | --- | --- |
| `gr2` | `ladderquery`; `Rankings` returns an empty type-1 table (unranked path), or with `TUBISOFT_NATIVE_RANKINGS=1` reads account totals from the shared ladder | [GR2 ranking proxy](../games/gr2/network.md#ranking-proxy-startup-0xcc), [shared ladder](../shared-ladder.md) |
| `r6` | `ladderquery`; `Rankings` reads R6's stored Elo ladder | [R6 ladders](../games/r6/network.md#ladders-and-the-tubisoft-elo-rating) |
| `bia`, `eib` | `ladderquery`; `Rankings` reads the title's stored versus ladder, or, with no store, answers a default table without stored rows | [BiA ladder](../games/bia/network.md#ladder), [EiB ladder](../games/eib/network.md#ladder) |
| `xiii`, `rod` | not composed | |

## Tests

`proxy`: black-box suites in `tests/service/proxy`.

```sh
scripts/go test ./tests/service/proxy/...
```
