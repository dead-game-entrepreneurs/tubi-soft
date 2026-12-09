# Ladder and results

Packages `internal/service/ladder` and `internal/service/results`. Index:
[services](README.md). Contract and operations:
[shared ladder notes](../shared-ladder.md).

## Role

In the original Game Service the **Proxy** fronted ladders that titles queried
for rankings. Tubisoft keeps one shared, account-backed ladder of raw match
statistics for titles whose results come from dedicated gameplay workers
rather than from the game client (the Python service's `ladder.py` and
`results_api.py`). It does not invent native rating formulas: boards are raw
totals scoped by product and optional mode. A title's own client-reported
ladder (R6's Elo, BiA's versus ladder) is a different thing, handled by the
[match](match.md) service.

| Package | Does |
| --- | --- |
| `ladder` | validates, normalizes and idempotently records one round's report; reads boards and one account's totals |
| `results` | the private HTTP endpoint workers POST reports to; authenticates them and records through `ladder` |

## Request flow (results API)

Loopback only (`127.0.0.1:<port>`; `Serve` refuses another listener); remote
workers reach it through an authenticated tunnel. One request per connection,
HTTP/1.0 responses, then a graceful close. At most 32 requests are handled at
once; header 8,192 bytes, body 1 to 65,536 bytes, 10 s read deadlines.

| Request | Response |
| --- | --- |
| not `POST /v1/results HTTP/1.0` or `HTTP/1.1`, duplicate or malformed headers, chunked encoding, bad `Content-Length`, invalid document | `400 {"error":"invalid-result"}` |
| `Authorization` is not `Bearer <secret>` of a granted worker (constant-time compare) | `401 {"error":"worker-authentication-required"}` |
| document's `worker` is not the authenticated worker, or its product is outside the grant | `403 {"error":"worker-scope"}` |
| same (worker, match, round) already stored with different content | `409 {"error":"conflicting-result"}` |
| a participant account does not exist (nothing stored) | `422 {"error":"unknown-account"}` |
| too many requests, or the store failed | `503 {"error":"capacity"}` or `{"error":"result-store-unavailable"}` |
| newly recorded | `201 {"inserted":true,"credited":<ranked>}` |
| identical retry | `200 {"inserted":false,"credited":<ranked>}` |

### Report validation (`ladder`)

`ladder.Parse` decodes strictly (UTF-8, one value, no duplicate fields, integers
without a fraction or exponent and within int64, no
unpaired `\uD800`-`\uDFFF` escapes, no non-finite numbers) and normalizes. An
account name folded by parsing may reach up to 3×128 characters when recorded,
since folding can expand a character; typed reports keep the 128 limit:

| Field | Rule |
| --- | --- |
| `schema` | exactly `tubisoft-match-result-v1` |
| `product`, `mode`, `worker`, `match` | tokens `[A-Za-z0-9_.:-]{1,96}` |
| `round` | 1 to 2^31-1 |
| `winner` | 2 (Alpha), 3 (Bravo) or null (draw) |
| `players` | 1 to 16; unique slots 0-15; account or null (guest), case-folded, unique; team 2 or 3; eight counters (`kills`, `deaths`, `team_kills`, `suicides`, `shots`, `hits`, `play_ms`, `rounds_won`) each 0 to 2^31-1 |
| `ranked` | ranked rounds need no guests and both teams present |

The canonical JSON (byte-identical to Python's
`json.dumps(sort_keys=True, separators=(',', ':'), ensure_ascii=True)`) is stored with its SHA-256 digest, which makes retries
idempotent. Boards (`Leaderboard`, `AccountStatistics`) count ranked rounds of
one product and optional mode, ordered by team wins, kills, then fewest
deaths; limit 1 to 100, offset up to 100,000.

## Configuration

| Setting | Effect |
| --- | --- |
| `TUBISOFT_RESULTS_KEYRING` | path of the worker keyring; set together with the port to enable the API |
| `TUBISOFT_RESULTS_PORT` (default 8081) | loopback port; must differ from the HTTP and game ports |
| `TUBISOFT_NATIVE_RANKINGS=1` | hands the shared ladder to titles as `title.Env.Rankings` (GR2 answers ranking queries from it) |

The keyring is a JSON list of 1 to 32 objects with exactly `worker`,
`key_file` and `products`. A relative `key_file` is relative to the keyring's
directory; its content without surrounding whitespace is the secret (32 to 256
printable ASCII bytes), and the whole file, whitespace included, is at most 256
bytes. Worker names and secrets must be unique. Secrets are
never formatted or logged.

## Title codec

None. Titles use the ladder only through `title.Env.Rankings` (a
`*ladder.Ladder`, nil unless native rankings are on); GR2 adapts it to
`proxy.RankingStore` for its ranking table.

## Collaborators

| Direction | What |
| --- | --- |
| `ladder` needs | `storage.ResultLadder` (PostgreSQL store, memory store in tests) |
| `results` needs | a `results.Recorder` (`*ladder.Ladder`) and the grants |
| consumers | `internal/server` creates one shared ladder on first use (native rankings or the results API); the [proxy](proxy.md) reads it through GR2's rankings |
| events, sessions, close hooks | none: neither runs inside a title runtime |

## Titles using it

| Title | Use | Evidence |
| --- | --- | --- |
| `gr2` | workers post round results; with `TUBISOFT_NATIVE_RANKINGS=1` the ranking proxy reads account totals | [GR2 worker match results](../games/gr2/workers.md#match-results), [shared ladder](../shared-ladder.md) |
| others | not used | |

## Tests

`ladder`: black-box suites in `tests/service/ladder`.

`results`: black-box suites in `tests/service/results` and in-package unit tests of internals in `internal/service/results`.

```sh
scripts/go test ./tests/service/ladder/... ./tests/service/results/... ./internal/service/results/...
```

PostgreSQL-backed cases run with `scripts/test-postgres -race ./tests/service/ladder/... ./tests/service/results/... ./internal/service/results/...`.
