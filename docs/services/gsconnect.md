# GSConnect

Package `internal/service/gsconnect`. Index: [services](README.md).

## Role

In the original Game Service, GSConnect was the bootstrap step: before
touching any GS socket a title fetched `gsinit.php` over HTTP and read its
router, launcher and NAT server addresses from the INI-style answer. Tubisoft
serves the same request (the Python service's `bootstrap.py`) for every
enabled title from one process-wide listener. Retail PS2 HTTP parsers see the
exact bytes, so this is a raw TCP server writing fixed HTTP/1.0 responses, not
`net/http`.

## Request flow

One request per connection; the server reads the request head (at most
8,192 bytes, 10 s read timeout), writes one response (10 s write timeout) and
closes.

| Request | Response |
| --- | --- |
| first line not `GET <target> <version>` | `400 Bad Request`, body `Bad request\r\n` |
| target with a non-ASCII byte, or one Python's `urlsplit` rejects (bad IPv6 brackets) | connection closed without a response |
| `GET /healthz` | `200 OK`, body `ok\n` |
| `GET /api/v1/stats` | `200 OK`, the public [stats document](stats.md) as `application/json` with `Cache-Control: no-store`; `500` if it cannot be built; `404` when the server sets no `Stats` provider |
| `GET /gsinit.php?dp=<product>` with exactly one `dp` value naming a configured product | `200 OK`, that title's body |
| anything else (other path, missing or repeated `dp`, unknown product) | `404 Not Found`, body `Not found\r\n` |

Every other response is `HTTP/1.0 <status>`, `Content-Type: text/plain`,
`Content-Length`, `Connection: close`. Query parsing reproduces
`urllib.parse.parse_qs` defaults (items without `=` or with an empty value are
dropped, `+` is a space, `%XX` is decoded in names and values). `Healthcheck(addr, timeout)` is the
client the container health check uses.

### The bootstrap body

`Body(info, address, routerPort, launcherPort, natAddress, natPort, chatPort)`
builds `key=value` lines joined by CRLF, under `[BootstrapSection]` when the
title has one. Values, in key order:

| # | Value | Default key |
| --- | --- | --- |
| 0 | advertised address | `routerip0` |
| 1 | router port | `routerport0` |
| 2 | launcher port | `routerlauncherport0` |
| 3 | NAT address (only when address and port are set) | `natserverip0` |
| 4 | NAT port | `natserverport0` |
| 5 | chat (IRC) address, when NAT is present and `chatPort` is not 0 | title key only |
| 6 | chat port | title key only |

A value without a key in the title's list is left out. Example for a title
with the `Servers` section (addresses are documentation examples):

```
[Servers]
RouterIP0=203.0.113.10
RouterPort0=30050
RouterLauncherPort0=30051
NATServerIP0=203.0.113.10
NATServerPort0=30052
IRCIP0=203.0.113.10
IRCPort0=30053
```

## Configuration

GSConnect has no `Options`; `internal/server` builds it from the process
configuration.

| Setting | Effect |
| --- | --- |
| `TUBISOFT_HTTP_BIND` (default `127.0.0.1`) | listener address; put a reverse proxy or port mapping in front for players |
| `TUBISOFT_HTTP_PORT` (default 8080) | listener port |
| `TUBISOFT_ADVERTISE_IP` | the address written into every body |
| `TUBISOFT_GAMES` and per-title port settings | which products are served and the ports in each body |

## Title codec

None. A title supplies its dialect through `game.Info`:

| Field | Use |
| --- | --- |
| `Product` | the `dp` value that selects the title |
| `BootstrapSection` | INI section header, or `""` for none |
| `BootstrapKeys` | key names in the order above; nil uses `game.DefaultBootstrapKeys` (lower-case, five keys) |
| `ChatPort` | default chat port; non-zero adds values 5 and 6 when the title has keys for them |

## Collaborators

None at run time. It keeps no sessions, publishes and subscribes to no topics,
and never touches a runtime's state lock: `internal/server` computes each
title's body once at startup and hands GSConnect a `product -> body` map.

## Titles using it

Every enabled title.

| Title | Section | Keys | Evidence |
| --- | --- | --- | --- |
| `xiii` | none | default lower-case | [XIII bootstrap](../games/xiii/online-workflow.md#bootstrap-and-product-selection) |
| `gr2` | `Servers` | `RouterIP0` ... `NATServerPort0` | [GR2 bootstrap](../games/gr2/network.md#bootstrap-a-concrete-difference) |
| `r6` | `Servers` | as GR2 | [R6 identity and bootstrap](../games/r6/network.md#identity-and-bootstrap) |
| `bia` | `Servers` | as GR2 | [BiA identity and bootstrap](../games/bia/network.md#identity-and-bootstrap) |
| `eib` | `Servers` | as GR2 plus `IRCIP0`, `IRCPort0` (chat port 30053) | [EiB identity and bootstrap](../games/eib/network.md#identity-and-bootstrap) |
| `rod` | none | default lower-case | [187 bootstrap](../games/rod/network.md#bootstrap-and-accounts) |

The chat values are written whenever `Info.ChatPort` is set, whether or not the
title composes the [chat service](chat.md).

## Tests

`gsconnect`: black-box suites in `tests/service/gsconnect`.

```sh
scripts/go test ./tests/service/gsconnect/...
```
