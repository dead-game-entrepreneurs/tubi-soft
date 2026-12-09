# Go port

Tubisoft was first written in Python (`src/ubisoft`, asyncio, SQLite). It was
ported to Go, laid out like Angelware: shared protocol code, shared services and
storage, and title adapters registered explicitly in `cmd/tubisoft/main.go`. The
Python service is gone from the tree but remains in Git history (last in
commit `147bb84`, the first Go commit; `9ddad39` is the last Python-only one). The current layout is described in [architecture.md](architecture.md).

## What changed for operators

- **Storage.** PostgreSQL (through pgx) replaces `/state/accounts.sqlite3` and
  `/state/router-private.pem`. Accounts, friends, ignores and countries remain
  global across titles; ladders are per title; the router key is a database row.
  Stored `name_key` values and scrypt hashes (N=16384, r=8, p=1, 32 bytes) are
  unchanged. `tubisoft-import-sqlite` copies an existing database once; see
  [Moving from the Python service](deployment.md#moving-from-the-python-service).
- **Networking.** The game service uses `network_mode: host`, as in Quetzal and
  Angelware, so listeners see clients' real addresses. This retired the
  `hostalias` workaround and Docker port publishing for game ports. PostgreSQL
  is published on loopback only.
- **Backups.** `pg_dump` replaces `tubisoft-admin backup`. `tubisoft-admin` keeps
  only `ladder -product X [-mode Y]`.
- **Image.** Static binaries on `scratch`, run as UID 10001 like the Python image,
  with the Go license at `/licenses/Go-LICENSE.txt`.

Settings added:

| Setting | Meaning |
| --- | --- |
| `TUBISOFT_DATABASE_URL` | PostgreSQL connection URL; Compose builds it from `TUBISOFT_PG_PORT` and passes `POSTGRES_PASSWORD` as `PGPASSWORD` (a password in the URL overrides it) |
| `TUBISOFT_LOG_LEVEL` | `debug`, `info`, `warn` or `error` |
| `POSTGRES_PASSWORD`, `TUBISOFT_PG_PORT` | Compose-level database password and loopback port |

Settings whose meaning changed:

| Setting | Python service | Go service |
| --- | --- | --- |
| `TUBISOFT_HTTP_BIND` | Host address Docker published the bootstrap on | Address the bootstrap binds (host networking) |
| `TUBISOFT_HTTP_PORT` | Container port (8080); `TUBISOFT_HTTP_PUBLISH_PORT` was the host port | Port the bootstrap binds; Compose default 18080 |
| `TUBISOFT_BIND_IP` | Fixed at `0.0.0.0` inside the container | Address the game listeners bind on the host |

Settings removed: `TUBISOFT_HOST_ALIAS`, `TUBISOFT_PUBLISH_IP` (use
`TUBISOFT_BIND_IP`), `TUBISOFT_STATE_DIR` and `TUBISOFT_HTTP_PUBLISH_PORT` (use
`TUBISOFT_HTTP_PORT`). 187's `TUBISOFT_ROD_RELAY_ADVERTISE_IP` and
`TUBISOFT_ROD_RELAY_BIND_IP` became `TUBISOFT_RELAY_ADVERTISE_IP` and
`TUBISOFT_RELAY_BIND_IP`, shared by every title's relay; its pool moved from
UDP 30400-30431 to 32400-32499. Its default mode stays the forced `relay`,
which is now the default for every peer-hosted title (`adaptive` is opt-in).
All other `TUBISOFT_*` settings kept their names and values.

## Account names

Account keys are case-folded exactly as the Python service did under CPython
3.13 (Unicode 15.1), so imported keys keep matching: the cased letters added
in Unicode 16 (such as U+1C89) are not folded, and Cherokee capitals stay as
they are, as Python's `casefold` left them. Folding maps each code point on its
own, so text can be folded in pieces. `storage.Fold` implements it.

## Legacy crypto

Retail clients need a 512-bit router key, which Go's `crypto/rsa` refuses.
`internal/protocol/gs` implements the PKCS #1 v1.5 operations and PKCS #8 key
encoding with `math/big` and `encoding/asn1`. Keys it writes loaded in the Python
service, and the reverse, so the imported key works unchanged.

## How parity was checked

The Python test suite was ported to Go by hand, test by test, keeping the
original scenarios (several Go tests still say so in their names). While both
implementations existed, a recorder (`tools/record_go_fixtures.py`) captured the
Python implementation's wire behavior into `internal/protocol/gs/testdata/vectors.json`; Go tests replay them
byte for byte, and CI checked the two could not drift. The recorder was removed
with the Python service. Retail coverage is recorded per title in
`docs/games/<slug>/`; server tests do not replace it.
