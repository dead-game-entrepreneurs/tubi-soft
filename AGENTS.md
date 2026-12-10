# Working on Tubisoft

Tubisoft revives Ubisoft's online Game Service for unmodified game clients (PS2
titles so far). One server runs every title; each title composes shared services
(GSConnect, router, friends, lobby, match, proxy, chat, NAT, host channel, relay)
and supplies small codecs. Read the [README](README.md) and [architecture](docs/architecture.md)
first, then the [service page](docs/services/README.md) and the title's notes
under `docs/games/<slug>/` before changing wire behavior.

## Where code goes

| Path | Owns |
| --- | --- |
| `cmd/tubisoft` | Process entry point; `definitions()` registers every title |
| `cmd/tubisoft-import-sqlite`, `cmd/tubisoft-admin` | One-time import from the Python service; private database maintenance |
| `internal/app` | `TUBISOFT_*` configuration, connection admission, JSON logging |
| `internal/server` | One runtime per enabled title: relay mode, chat, NAT, GSConnect, dedicated polling, listeners |
| `internal/service` | Framework: `Runtime` and `Runtime.Mu`, `Session`, dispatch, events, the bounded outbox |
| `internal/service/<name>` | Shared service behavior and its options or codec interface |
| `internal/title` | `Definition`, `Services`, `Connectivity` and `Assemble` (registration order) |
| `internal/game` | `game.Info` and value helpers shared by titles |
| `internal/games/<slug>` | A title's identity, composition, codecs, wire formats and policy |
| `internal/protocol/{gs,srp,classify}` | GS framing and crypto, reliable-UDP datagrams, traffic classification |
| `internal/storage` | Store interfaces, the PostgreSQL and memory stores, embedded migrations |
| `tests/` | Public-API suites mirroring the source path; harnesses in `tests/support` |
| `tools/`, `ghidra/` | Research scripts for your own discs; the publication audit |

Shared behavior belongs in `internal/service/<name>`; title wire formats and
policy belong in `internal/games/<slug>`. A shared service never checks a
title's slug: add an option or a codec hook instead. Services depend on each
other through small consumer-side interfaces, and state is guarded by
`Runtime.Mu`, released only around storage calls (`Session.Storage`,
`Session.Unlocked`). Adding a title follows
[Adding a title](docs/architecture.md#adding-a-title); also add its slot to
[ports](docs/ports.md), its settings to `compose.yaml` and `.env.example`, its
rows to the README tables and the [composition table](docs/services/README.md),
its `Definition()` to `tests/title/connectivity_test.go`, and its product to
the Compose bootstrap check in `.github/workflows/ci.yml`.

## Work from client evidence

1. Identify the title, region, disc serial and menu action. Trace the path
   through the client and the server before editing either side.
2. Establish wire behavior from Ghidra (scripts in `ghidra/`), the PCSX2
   debugger, a redacted capture, or a retail test. Cite client addresses and
   retail runs in the title's notes, and label what was observed, what was read
   from client code, and what is still a candidate.
3. Reproduce the problem over the wire with `tests/support/titletest` (a whole
   title as the server assembles it) or `servicetest`/`lobbytest`, and add a
   focused regression case. Use synthetic accounts and frames.

Changing a game's connectivity (peer handoff, NAT, relay) needs a relay
assessment in the pull request or `docs/games/<slug>/`. Peer-hosted titles have
a relay codec and default to forced relay. Declare an `Adaptive` signal only
with its failure and success signals and evidence documented, including
working-direct and blocked-direct outcomes. `direct` is an operator override for
LAN testing, never a default. See the [relay service](docs/services/relay.md).

## Verify

`scripts/go` runs the Go version pinned in [go.mod](go.mod) in Docker. CI
(`.github/workflows/ci.yml`) runs the equivalent of:

```sh
scripts/go fmt ./...
scripts/go vet ./...
scripts/go mod tidy -diff
scripts/go test ./...
scripts/test-postgres -race ./...   # disposable PostgreSQL, ~5 minutes
python3 tools/publication_audit.py --git
python3 -m unittest discover -s tools -p 'test_*.py'
```

`scripts/go test -race` needs cgo; use `scripts/test-postgres` or set
`TUBISOFT_GO_IMAGE=golang:1.27.4`. The audit's `--git` mode reads only tracked
and staged files, so `git add` new files first. A push to `main` deploys to
production automatically ([deployment](docs/deployment.md#automatic-deployment)).

## Docs, logs and publication

Keep handwritten code comments to two lines; put protocol rationale in
`docs/games/<slug>/` and link to it. Update `.env.example`, `compose.yaml`,
`docs/ports.md` and the README together when a setting or port changes.

Logging follows [docs/logging.md](docs/logging.md): client IPs and account names
are logged on purpose; passwords, message text, keys, cipher material and
tickets never are. One `info` line per meaningful event; packet flows at
`debug`.

Docs, tests and fixtures use only documentation addresses (192.0.2.0/24,
198.51.100.0/24, 203.0.113.0/24) and loopback; the audit rejects other IPv4
addresses, email addresses, home-directory paths and key material. Never commit
`.env` files, credentials, database dumps, captures, logs, disc images or
extracted game code, or decompiler output
([publication boundary](docs/deployment.md#publication-boundary)).
