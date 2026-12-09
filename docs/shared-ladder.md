# Shared raw-stat ladder and private result ingestion

Accounts live in the service's PostgreSQL database. `internal/service/ladder` records
worker reports in two tables, `ladder_events` and `ladder_results`, created by
migration `0002_ladder.sql` in `internal/storage/migrations`. Result rows
reference `accounts(name_key)`; a null account is a guest. Existing scrypt
credentials and login behavior are unchanged. A `pg_dump` of the database
includes these tables. The import from the Python service copies existing
`ladder_events` and `ladder_results` rows verbatim (see
[Moving from the Python service](deployment.md#moving-from-the-python-service)).

## Versioned result contract

The exact `tubisoft-match-result-v1` object has these fields:

| Field | Contract |
| --- | --- |
| schema | `tubisoft-match-result-v1` |
| product / mode | Title identity and mode slug; separate board scopes |
| worker / match / round | Bounded worker ID, unique process-run match ID and positive round number; together the retry identity |
| winner | 2 (Alpha), 3 (Bravo) or null (draw) |
| ranked | Explicit Boolean; ranked requires verified account participants on both sides |
| players | 1–16 rows containing only slot (0–15), account (shared canonical name or null), team (2/3) and stats |
| stats | Exact nonnegative signed-32-bit counters: kills, deaths, team_kills, suicides, shots, hits, play_ms, rounds_won |

Unknown fields, duplicate accounts/slots, missing statistics, booleans used as
integers and unknown account references are rejected. A transaction inserts the
whole round or nothing. Canonical account case/order makes equivalent retries
identical; `ladder_events` keeps the canonical document and its SHA-256 digest.
Identical retries return their original credit decision; changed content under
the same event ID returns a conflict. Concurrent retries credit one round.
Unranked reports are retained but never contribute to boards.

**Worker authentication and player account authentication are distinct.** The
private ingestion endpoint trusts an authorized worker to report verified
principals. It does not authenticate a client-supplied player name. GR2's current
open gameplay worker admits guests; its live reports are therefore unranked.
A verified GS-to-gameplay identity handoff remains necessary for live account
credit. Guest play is unaffected and no tester allowlist is introduced.

## Optional ingestion service

`internal/service/results` serves the endpoint. It is disabled by default and starts
only when both variables are set:

```sh
TUBISOFT_RESULTS_PORT=8081
TUBISOFT_RESULTS_KEYRING=/run/tubisoft/private-worker-grants.json
```

The keyring format is unchanged from the Python service. It is a private JSON
list of 1 to 32 entries. Each entry has exactly `worker`, `key_file` and
`products`, for example a worker ID and `["GHOSTRECON2PS2"]`. `key_file` points
to a separate private file containing a unique printable random key of 32 to
256 bytes; surrounding whitespace is ignored but counts toward the file's
256-byte limit, as in the Python service. Relative paths resolve against
the keyring's directory. Worker names and keys must be unique. Do not commit
either file; use mode 0600, readable by UID 10001. The worker identity/product
scope must match the incoming report.

`compose.yaml` does not pass these variables or mount a keyring. Enable
ingestion with a private Compose overlay that adds both variables to
`game-service` and mounts the keyring directory read-only (the container's
root filesystem is read-only). The port must differ from the bootstrap and
game ports; configuration validation refuses an overlap.

The listener always binds `127.0.0.1`. Because the service uses host networking,
that is the **host's** loopback, not a container-private one: any process on
the host can connect to it, and only the worker keyring authentication keeps
other local processes from recording results. Never expose it as a public account endpoint or forward it through the
public reverse proxy.

The HTTP route is `POST /v1/results` with `Authorization: Bearer <private-key>`.
The handler bounds headers, body, active requests and timeouts, and closes the
connection after each HTTP/1.0 response. It logs no report body or credentials.
Responses:

| Status | Meaning |
| --- | --- |
| 201 / 200 | New / identical existing result; Boolean `inserted` and `credited` receipt |
| 400 / 401 / 403 | Invalid schema / worker authentication / worker or product scope |
| 409 / 422 | Conflicting retry / unknown shared account; entire report rejected |
| 503 | Capacity or database unavailable; retry later |

Worker keys are trusted report-writing authority, scoped per product. They do
not establish the original Ubisoft skill formula or prove retail gameplay.
There is no automated report retention or blocked-report correction UI yet.

## Board policy and native GR2 adapter

Raw boards are product-scoped, optionally mode-scoped. Ordering is **Tubisoft
policy**: team wins descending, kills descending, deaths ascending, canonical
account as tie-breaker. This is not Ubisoft Elo/skill/rating. Hits may exceed shots
because one shot can produce several source hit events; ratios are not invented.
The service stores no country/geolocation data for these boards.

Inspect privately with `tubisoft-admin`, which reads `TUBISOFT_DATABASE_URL` and
prints the first 100 ranked accounts as JSON:

```sh
docker compose exec game-service /tubisoft-admin ladder -product GHOSTRECON2PS2 -mode assault
```

An experimental native query adapter is separately opt-in:
`TUBISOFT_NATIVE_RANKINGS=1` (Compose passes it, default 0). Default
behavior remains the verified empty-success response. The adapter
(`internal/games/gr2/ladder.go`, ported from the Python service's
`games/gr2_ladder.py`) follows the original table and column contract
(`0x4f4fd0`, `0x406130`, `0x4057c0`, `0x4071e0`–`0x4073e0`) and implements
only the observed selector 4 (named aliases),
ladders 0 (overall), 1 Assault, 2 Sabotage, 3 Onslaught, 4 Team Survival.
Unsupported selectors/sort/filter/columns keep the empty path. A non-empty
response returns the recovered nine-column table: GLOBAL_RANK, ALIAS, COUNTRY,
COUNTRY_ID, GRADE, SCORE, KILL, TEAMKILL, DEATH. Both transport and application
query IDs are kept.

For this new policy, SCORE is team wins, GRADE is zero, COUNTRY is empty and
COUNTRY_ID is zero. Table encoding and integer/string cell handling are tested;
**a populated table has not been accepted by a retail client yet**. Original
column-type descriptor spelling, other row-selection semantics, skill/grade
formulas and grade-dependent menu behavior still need retail/reference proof.
Do not enable it in production merely because the ledger tests pass.

The GR2 repository's `tools/gr2_results_lab.py` exercises the real loopback ingest,
duplicate/guest behavior, mode isolation and native codec roundtrip with
synthetic accounts. Go tests in `internal/service/ladder`, `internal/service/results` and
`internal/storage` cover concurrent retries, atomic rollback, guest rounds,
boards and the PostgreSQL tables (`scripts/test-postgres -race ./...`). No original game assets are needed.
