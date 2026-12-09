# Router

Package `internal/service/router`. Index: [services](README.md).

## Role

The ubi-gs wiki's **Router** is the client's first GS connection: it
negotiates the session keys, creates and verifies accounts, then points the
client at the wait module, which in the original system was a separate server
holding the player's persistent session. Tubisoft serves the router, the
launcher and the wait module on the same runtime (the wait module's address is
the router's own): the router service owns the key exchange, account requests,
the wait-module address and login, its heartbeat and login notices, and the
**sign-in handoffs** that let a verified account open its next connection
(wait module, lobby server, host channel). Every title has a router; it is not
optional in `title.Services`.

## Messages it owns

Registered after the [proxy](proxy.md), so the proxy route sees `5d`, `3a` and
`4d` first. "Plain" messages have an XOR body; "encrypted" ones are decoded
with the session's Blowfish keys. Replies keep the request's routing
(`gs.ResponseHeader`). A handler that does not take a message passes it on; if
no service takes it, the connection closes.

| Type | Kind | Taken when | Reply | Closes when |
| --- | --- | --- | --- | --- |
| `db` key exchange | plain | always (the router is the only owner) | step `1`: same type `["1", ["1", len, router public key]]`; step `2`: same type `["2", ["1", len, server key encrypted to the game's key]]`, then the session's ciphers are installed | body is not `["1"\|"2", [_, _, binary]]`, step 2 before step 1, the client key is not 16 bytes, or any RSA error |
| `01` new user | encrypted | exactly 7 strings | created: `26 [bin 01]`; refused: `27 [Options.AccountFailure(1, reason)]`, or no reply when that is nil | not after a reply: the game closes the connection (R6 reads a queued reply on its next tick only while connected, so a close right behind the reply can lose it on a slow client; see [R6 account creation](../games/r6/network.md#account-creation)), else the idle timeout does; closes when throttled or when a refusal has no reply (the Python service closed after every account request) |
| `66` local login | encrypted | 3 strings and a binary | accepted: `26 [bin 66]`; sets `Session.Account` and refreshes the authenticated pair | refused (after an optional `27 [AccountFailure(0x66, "unknown-account" or "password")]`); throttled |
| `66` launcher login | encrypted | 3 strings, **only on the launcher listener** | accepted: `26 [bin 66, [""]]`; sets `Session.Account` | refused or throttled (no reply) |
| `5d` wait-module address | plain | `Session.Account` is set (a router or launcher login on this connection) | `26 [bin 5d, [WaitHost, bin(port u16 LE, 0, 0)]]`; grants a 120 s handoff for this IP and account after pruning expired ones | never |
| `4d` wait-module login | plain | non-empty, one string (the user), the session has ciphers | `26 [bin 4d]`; sets `Session.User` to the name as sent | no unexpired handoff for this IP and name (consumed either way) |
| `3a` heartbeat | plain | empty body and `Session.User` is set | empty reply of the same type; refreshes the authenticated pair | never |
| `de` login notices | plain | non-empty and `Session.User` is set | `26 [bin de, [notices...]]` | `Options.Notices` is nil (unsupported) or returns an error |

Throttling is the process access policy's per-IP authentication limit
(`Session.AllowAuthentication`); account storage runs with the state lock
released (`Session.Storage`), inside the policy's hashing slots.

### Handoffs

`Handoffs` is a map from (source IP, case-folded account) to an expiry,
guarded by `Runtime.Mu`; each runtime has its own, so a handoff never crosses
titles. `HandoffDuration` is 120 s.

| Method | Used by |
| --- | --- |
| `GrantDefault(ip, user)` | router `5d`; lobby operation 3 |
| `Grant(ip, user, until)` | lobby launcher registration (`d5`), until the room's pending deadline |
| `Take(ip, user)` (consumes) | router `4d`; lobby `d2`; host channel login |
| `Valid(ip, user)`, `AnyFor(ip)` | host channel (admits datagrams, checks before activating a room) |
| `Authenticate(ip, user)` | local login and heartbeats record an authenticated pair; like the Python service, nothing reads it yet |

## Configuration

`router.Options`:

| Field | Effect |
| --- | --- |
| `AccountFailure func(messageType int, reason string) []gs.Value` | body of the `27` failure for a refused `01` (reason `duplicate` or a `storage.CreationProblem` such as `username`/`password`) or `66` (`unknown-account`, `password`). Nil, or a nil result, sends nothing and the connection closes. |
| `Notices func(fields []gs.Value) ([]gs.Value, error)` | answers `de` with the two news items. Nil leaves login notices unsupported (`de` closes). |

The news text comes from `game.Info.News`, overridden per title by
`TUBISOFT_<SLUG>_NEWS_1` and `_2` (printable ASCII, at most 512 characters; a
single space blanks an item). `internal/server` supplies the RSA key, the
advertised address (`TUBISOFT_ADVERTISE_IP`) and the router port that `5d`
returns.

## Title codec

There is no codec interface or `Base`: the two hooks above are plain
functions. Defaults when absent: no failure reply, and login notices
unsupported.

## Collaborators

| Direction | What |
| --- | --- |
| needs | `Runtime.Store` (accounts: create, verify, find), `Runtime.Access` |
| provides | `Handoffs()` to the [lobby](lobby.md) and the [host channel](hostchannel.md) (the host channel consumes it through its own `Handoffs` interface) |
| per-session state | the game's RSA public key between key-exchange steps (`service.State` key `router`); the ciphers, `Account` and `User` on `Session` |
| events | none published or subscribed |
| close hook | none |

## Titles using it

Every title.

| Title | `AccountFailure` | `Notices` | Evidence |
| --- | --- | --- | --- |
| `xiii` | - | - (`de` closes) | [router, account and wait module](../games/xiii/online-workflow.md#router-account-and-wait-module) |
| `gr2` | - | one language (`en`, `de`, `fr`, `es`, `it`) in, news pair out | [GR2 login text](../games/gr2/network.md#language-specific-login-text-0xde) |
| `r6` | - | one supported language in, news pair out | [R6 sign-in](../games/r6/network.md#sign-in-sequence), [Latest News](../games/r6/network.md#latest-news) |
| `rod` | `66`: 4 (unknown name), 15 (password); `01`: 1 (exists); body `[bin type, [bin(code,0,0,0)]]` | one language in, news pair out | [187 bootstrap and accounts](../games/rod/network.md#bootstrap-and-accounts) |
| `bia` | - | one supported language in, news pair out | [BiA sign-in](../games/bia/network.md#sign-in-sequence) |
| `eib` | `01` only: 1 (exists), 3 (name not allowed), 11 (password not allowed); body as 187's | BiA's | [EiB account creation](../games/eib/network.md#account-creation-retail-run-1) |

## Tests

`router`: black-box suites in `tests/service/router` and in-package unit tests of internals in `internal/service/router`.

```sh
scripts/go test ./tests/service/router/... ./internal/service/router/...
```
