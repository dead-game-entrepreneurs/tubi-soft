# Go port

Tubisoft is moving from Python to Go, laid out like Angelware: shared protocol code,
shared services and storage, and title adapters registered explicitly in
`cmd/tubisoft/main.go`. The Python service under `src/` stays the production
service until the cutover phase. Each phase is one pull request.

## Decisions

- **Storage:** PostgreSQL through pgx, with embedded migrations under an advisory lock
  as in Angelware. Accounts, friends, ignores and countries remain global across
  titles; ladders are per title. A one-time `tubisoft-import-sqlite` command copies
  `accounts.sqlite3`, keeping stored `name_key` values verbatim and the existing
  scrypt hashes (N=16384, r=8, p=1, 32 bytes). The router key moves into the database.
- **Networking:** `network_mode: host`, as in Quetzal and Angelware. This retires
  `hostalias.py`; listeners bind `TUBISOFT_BIND_IP` directly.
- **Configuration:** the existing `TUBISOFT_*` environment variables, unchanged.
- **Legacy crypto:** retail clients need a 512-bit router key, which `crypto/rsa`
  refuses. `internal/protocol/gs` implements the PKCS #1 v1.5 operations and PKCS #8
  key encoding with `math/big` and `encoding/asn1`. Keys it writes load in the
  Python service, and the reverse.
- **Image:** a static binary on `scratch`, run as UID 10001 like the current image.

## Parity checks

`tools/record_go_fixtures.py` records the Python implementation's wire behavior into
`internal/*/testdata`. Go tests replay those vectors byte for byte, and the Python CI
job runs the recorder with `--check` so the two cannot drift silently while both
exist. Behavioral tests are ported by hand, and each title gets a PCSX2 retail check
before it is enabled in Go.

## Phases

1. **Scaffold and protocol** (done): `go.mod`, `scripts/go`, `cmd/tubisoft`,
   `internal/protocol/gs` (frames, data lists, XOR transform, RSA, Blowfish) and the
   fixture recorder.
2. **Platform:** PostgreSQL storage with a memory store for tests, the SQLite import
   command, configuration and validation, access limits, address-pseudonymizing
   logs, and the bootstrap HTTP server.
3. **Lobby core with XIII:** router and launcher sessions, rooms, reliable UDP, NAT
   and proxy, with a loopback key-exchange and cross-title isolation test.
4. **Other titles:** GR2 and its worker directory, Rainbow Six 3, Brothers in Arms
   and Earned in Blood (ladders, chat), 187 Ride or Die and its relay, and the
   results API.
5. **Cutover:** Dockerfile and Compose (PostgreSQL, host networking), the import
   runbook, Go dependency license notices, removal of the Python service and a
   documentation rewrite.

## Development

```sh
scripts/go test ./...
TUBISOFT_GO_IMAGE=golang:1.27.4 scripts/go test -race ./...   # the race detector needs cgo
scripts/go vet ./...
python tools/record_go_fixtures.py --check
```

`scripts/go` runs the pinned Go toolchain in Docker; no local Go install is needed.
