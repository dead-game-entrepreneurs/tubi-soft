# Tubisoft Game Service

A revival of Ubisoft's online Game Service for PS2 games, so unmodified discs can
sign in and play online again. The name is a play on Tubi and Ubisoft.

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
- Per-game protocol notes: `docs/games/<slug>/`

## Supported games

| Game | Slug | Product (`dp`) |
| --- | --- | --- |
| XIII | `xiii` | `XIIIPS2US` |
| Tom Clancy's Ghost Recon 2 | `gr2` | `GHOSTRECON2PS2` |
| Tom Clancy's Rainbow Six 3 | `r6` | `RAINBOWSIX3PS2US` |
| Brothers in Arms: Road to Hill 30 | `bia` | `BROTHERSINARMSPS2US` |
| Brothers in Arms: Earned in Blood | `eib` | `BIAEIBPS2US` |
| 187 Ride or Die | `rod` | `RODPS2US` |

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

Compose starts PostgreSQL and the game service. The game service uses host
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
the bootstrap. The PS2's DNAS check is a separate service that is not part of
this repository; use your existing DNAS setup.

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

Player-hosted games route peers through the relay when direct connections
don't work. By default each game tries adaptive relay: players connect directly
first, and a host whose direct attempt times out or fails is routed through the
relay from then on, through the relay port reserved at its sign-in NAT check
(no new check by the game). Every peer-hosted game defaults to adaptive; retail
testing of it is pending. If a game does not recover that way in testing, set
`TUBISOFT_<SLUG>_RELAY_MODE=relay` to relay everyone. `TUBISOFT_<SLUG>_RELAY_MODE`
(`adaptive`, `relay`, `direct`) overrides the default; `direct` turns the
relay off, logs a warning and is meant only for LAN testing.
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
scripts/go test ./...
scripts/test-postgres -race ./...   # adds the PostgreSQL-backed tests
scripts/go vet ./...
python tools/publication_audit.py
```

Tests use testify. Suites that test a package through its public API live in
`tests/`; unit tests of internals sit next to the code. CI runs formatting, vet,
the race-detector suite against PostgreSQL, the publication audit, and a Compose
start-up check; it never deploys. Pull requests are reviewed by CodeRabbit
(`.coderabbit.yaml`); adding or changing a game's connectivity requires a relay
assessment, as described in [Architecture](docs/architecture.md#adding-a-title).

Research tools for analysing your own discs are Python scripts under `tools/`
(for example `python tools/extract_disc.py '/path/to/XIII (USA).iso'`), with
Ghidra scripts under `ghidra/`. No game assets, extracted code, captures,
credentials or deployment secrets are distributed.

## License

Original project code is licensed under **GPLv3**. Referenced code and the Go
modules shipped in the image keep their [third-party notices](THIRD_PARTY_NOTICES.md).
