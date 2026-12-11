<p align="center"><img src="docs/images/tubi-soft.jpg" alt="tubi-soft" width="480"></p>

# Tubisoft Game Service

A revival of Ubisoft's online Game Service, so unmodified games can sign in and
play online again. The name is a play on Tubi and Ubisoft.

The supported games so far are PlayStation 2 titles, but nothing in the server is
tied to one platform: any game that spoke the Game Service protocol can be added.

One server runs every supported game. Players create one account and use it in
all of them. Each game gets the online features it shipped with: accounts and
sign-in, friends and presence, messages and ignore lists, lobbies and
matchmaking, rankings, chat, and NAT traversal with a relay so players behind
home routers or carrier-grade NAT can host and join.

## How it works

The original Game Service was a set of cooperating services, and Tubisoft keeps
that shape: GSConnect (bootstrap), the router (sign-in), friends, the lobby
server, matches, the proxy (rankings), chat, NAT discovery and a peer relay. Each
game composes the services it uses and supplies small codecs for its own record
layouts, so adding a game means writing those codecs, not a new server.

- [Architecture](docs/architecture.md): services, how games compose them, adding a game
- [Service reference](docs/services/README.md): what each service does and which messages it owns
- [Ports and packet identification](docs/ports.md)
- [Logging](docs/logging.md)
- [Stats API](docs/stats-api.md): the public, read-only `GET /api/v1/stats` document (counts and game settings, no names)
- Per-game protocol notes: `docs/games/<slug>/`

## Supported games

| Game | Platform | Slug | Product (`dp`) |
| --- | --- | --- | --- |
| XIII | PS2 | `xiii` | `XIIIPS2US` |
| Tom Clancy's Ghost Recon 2 | PS2 | `gr2` | `GHOSTRECON2PS2` |
| Tom Clancy's Rainbow Six 3 | PS2 | `r6` | `RAINBOWSIX3PS2US` |
| Brothers in Arms: Road to Hill 30 | PS2 | `bia` | `BROTHERSINARMSPS2US` |
| Brothers in Arms: Earned in Blood | PS2 | `eib` | `BIAEIBPS2US` |
| 187 Ride or Die | PS2 | `rod` | `RODPS2US` |

[Adding a game](docs/architecture.md#adding-a-title) covers bringing another
title, from any platform, onto the server.

Every game is enabled by default; set `TUBISOFT_GAMES` to a comma-separated
list of slugs to run fewer.
Ghost Recon 2 plays on dedicated servers rather than player-hosted games; run one
with [gr2-ps2-dedicated-server](https://github.com/princebyyourlogic/gr2-ps2-dedicated-server)
and point Tubisoft at it ([GR2 workers](docs/games/gr2/workers.md)).

## Running a server

Requires Docker with Compose on a Linux host.

```sh
cp .env.example .env
chmod 600 .env
# Set TUBISOFT_ADVERTISE_IP (the IPv4 players reach) and POSTGRES_PASSWORD.
docker compose up -d --build
curl --noproxy '*' 'http://127.0.0.1:18080/healthz'
```

Compose starts PostgreSQL and the game service; to use an existing PostgreSQL
server instead, see [Using an external PostgreSQL](docs/deployment.md#using-an-external-postgresql).
The game service uses host
networking so it sees players' real addresses; on a host with several IPv4
addresses, set `TUBISOFT_BIND_IP` to the one Tubisoft should use.
[Deployment](docs/deployment.md) covers configuration, backups, upgrades and
moving from the earlier Python service.

### DNS

Point these names at the server for every enabled game:

| Name | Why |
| --- | --- |
| `gsconnect.ubisoft.com` | GSConnect bootstrap (`/gsinit.php`), HTTP on TCP 80 |

Everything else (router, NAT, chat and relay addresses) is handed to the game by
the bootstrap. Platform services the games check before reaching the Game
Service, such as the PS2's DNAS, are not part of this repository; use your
existing setup for those.

The bootstrap listens on `127.0.0.1:18080` by default so an existing web server
can own port 80: add [deploy/nginx-bootstrap.conf](deploy/nginx-bootstrap.conf)
(or [the standalone vhost](deploy/nginx-tubisoft.conf)) to it.

### Ports to open

For each enabled game, open its control block and relay pool (defaults; see
[docs/ports.md](docs/ports.md) for the layout and overrides):

| Game | TCP | UDP |
| --- | --- | --- |
| `xiii` | 30000-30001 | 30000, 30002, relay 32000-32099 |
| `gr2` | 30010-30011 | 30010, 30012 |
| `r6` | 30020-30021 | 30020, 30022, relay 32200-32299 |
| `bia` | 30030-30031 | 30030, 30032, relay 32300-32399 |
| `rod` | 30040-30041 | 30040, 30042, relay 32400-32499 |
| `eib` | 30050-30051, 30053 (chat) | 30050, 30052, relay 32500-32599 |

Plus TCP 80 on your web server for the bootstrap. PostgreSQL and the bootstrap
listener stay on loopback.

### Relay

Player-hosted games (all but GR2, which uses dedicated servers) route every
player's gameplay through the server's relay by default, as the original
service did, so players behind NAT or CGNAT can host and join.
`TUBISOFT_<SLUG>_RELAY_MODE` overrides the default: `adaptive` (opt-in, for
titles that declare a signal) tries direct connections first and relays a host
after a direct attempt fails; `direct` turns the relay off, logs a warning and
is meant only for LAN testing.
`TUBISOFT_RELAY_ADVERTISE_IP` and `TUBISOFT_RELAY_BIND_IP` default to the
server's addresses; `TUBISOFT_<SLUG>_RELAY_FIRST_PORT`/`_LAST_PORT` move a pool.
See the [relay service](docs/services/relay.md).

## Accounts, data and logs

Accounts, friends, ignore lists, ladders and the router key live in PostgreSQL
(the `tubisoft-postgres` volume). Passwords are stored as salted scrypt hashes.
The games use obsolete RSA/Blowfish formats, so players should use a password
unique to the game. Back up with `pg_dump` ([details](docs/deployment.md#backup-and-restore)).

Logs contain client IP addresses and account names, so keep them as private as
the database; passwords, message text and keys are never logged.
`TUBISOFT_LOG_LEVEL=debug` adds packet flows.

## Development

`scripts/go` runs the pinned Go toolchain in Docker; no local Go install is needed.

```sh
scripts/go fmt ./...
scripts/go vet ./...
scripts/go mod tidy -diff
scripts/go test ./...
scripts/test-postgres -race ./...   # adds the PostgreSQL-backed tests
python3 tools/publication_audit.py --git
python3 -m unittest discover -s tools -p 'test_*.py'
```

The race detector needs cgo, which the default image lacks: use
`scripts/test-postgres` as above. The audit's `--git` mode checks tracked and
staged files, so `git add` new files before running it.

Tests use testify. Suites that test a package through its public API live in
`tests/`; unit tests of internals sit next to the code. CI runs formatting, vet,
the race-detector suite against PostgreSQL, the publication audit, and a Compose
start-up check. A push to `main` that passes it is deployed automatically,
which restarts the game service ([automatic deployment](docs/deployment.md#automatic-deployment)).
Pull requests are reviewed by CodeRabbit
(`.coderabbit.yaml`); adding or changing a game's connectivity requires a relay
assessment, as described in [Architecture](docs/architecture.md#adding-a-title).

Research tools for analysing your own copies of the games are Python scripts
under `tools/` (for example `python tools/extract_disc.py '/path/to/XIII (USA).iso'`), with
Ghidra scripts under `ghidra/`. No game assets, extracted code, captures,
credentials or deployment secrets are distributed.

## License

Original project code is licensed under **GPLv3**. Referenced code and the Go
modules shipped in the image keep their [third-party notices](THIRD_PARTY_NOTICES.md).
