# Tubisoft Game Service

An experimental Ubisoft Game Services revival for PS2. The name is a play on Tubi and Ubisoft.

Two unmodified **XIII USA** clients (`SLUS-20677`, CRC `FCD97245`) have created accounts, signed in, discovered a room, joined the same LAN match, and played together. NAT discovery, host-side peer-opening notifications, score-list updates, and host-exit room removal have been exercised. This release packages that implementation for an **open beta**. Anyone can create a game account and connect; no tester approval or IP enrollment is required.

The service is written in Go and organized like the original Ubisoft Game Service: standalone services (`internal/service/<name>`: GSConnect, router, proxy, friends, chat, lobby, match, host channel, NAT, relay, ladder) that each title composes in `internal/games/<slug>`, on shared GS framing and crypto (`internal/protocol/gs`) and PostgreSQL storage (`internal/storage`). Existing accounts work across enabled games without copying credentials. See the [architecture](docs/architecture.md) and the [service reference](docs/services/README.md).

XIII remains enabled by default. Ghost Recon 2 is an opt-in experimental profile with shared accounts, native bootstrap, login, lobby discovery and empty ranking-table startup. A separate owned-disc gameplay worker can advertise a dedicated Assault room. An unmodified retail client has discovered that room, joined and reached player setup/Ready; movement, combat and round transitions still need multi-player testing. Persistent GR2 rankings are not implemented.

Rainbow Six 3 (`r6`, `RAINBOWSIX3PS2US`) is a second opt-in experimental profile. Two retail clients (PCSX2) have signed in, hosted and joined each other's games, played rounds with results recorded on a Tubisoft ladder (its own Elo rating, not Ubisoft's formula), and used friends, messages, the ignore list and country settings. It has only been tested with two players, and the dedicated-server sign-in stages are not traced. Enable it with `TUBISOFT_GAMES=xiii,r6` in `.env`; `compose.yaml` already passes its settings, and its ports open once it is enabled. See [Rainbow Six 3 notes](docs/games/r6/network.md).

Brothers in Arms: Road to Hill 30 (`bia`, `BROTHERSINARMSPS2US`) is a third opt-in experimental profile. Two retail clients (PCSX2) have signed in, created and joined protected matches, joined a friend's game from the friends list, and played Friendly and Ladder matches to the end, including a next round in the same room. Results feed a stored ladder whose SCORE is Tubisoft's own rule (3 points per Ladder win, 1 per other Ladder match), not Ubisoft's original formula; Ladder results reach the in-game Stats screen. Enable it with `TUBISOFT_GAMES=xiii,bia`; it listens on ports 30030-30032. See [Brothers in Arms notes](docs/games/bia/network.md).

Brothers in Arms: Earned in Blood (`eib`, `BIAEIBPS2US`) builds on the Road to Hill 30 profile, which uses the same GS client library and lobby protocol. It adds skirmish match results and skirmish ladder boards, kept apart from Road to Hill 30's ladder. Two retail clients (PCSX2) have signed in, played Adversarial and skirmish Ladder rounds, read the boards and joined a friend. A small chat (IRC) server carries the game's lobby invitations. Enable it with `TUBISOFT_GAMES=xiii,eib`; it listens on ports 30050-30052, and TCP 30053 for chat. See [Earned in Blood notes](docs/games/eib/network.md).

The independent Python gameplay worker, private data preparation tools and historical emulator research live in [gr2-ps2-dedicated-server](https://github.com/princebyyourlogic/gr2-ps2-dedicated-server). Tubisoft contains only shared services and the validated worker-directory interface. See [GR2 workers](docs/games/gr2/workers.md) and [GR2 protocol research](docs/games/gr2/network.md).

187 Ride or Die USA (`rod`, `RODPS2US`) has an opt-in experimental adapter for shared accounts, News, lobby/catalog discovery, protected rooms, membership, player/settings updates and match transitions. Retail clients have created accounts, signed in, hosted rooms and joined over both direct UDP and the optional forced relay. The relay targets two-player rooms; race gameplay, repeated joins and larger relay rooms remain unverified. Enable it with `TUBISOFT_GAMES=xiii,rod`; `compose.yaml` includes its settings, and it listens on ports 30040-30042. Direct mode is the default, and the optional relay overlay explicitly enables relay mode without adaptive switching. See the [protocol notes and validation limits](docs/games/rod/network.md).

## Run a beta instance

Requires Docker with Compose on a Linux host (the game service uses host networking). The image is self-contained; no TSFP checkout, disc image, or existing lab image is needed.

```sh
cp .env.example .env
chmod 600 .env
# Set POSTGRES_PASSWORD and the advertised IPv4 address (TUBISOFT_ADVERTISE_IP).
# Open access is the default.
docker compose up -d --build
docker compose ps
curl --noproxy '*' 'http://127.0.0.1:18080/healthz'
curl --noproxy '*' 'http://127.0.0.1:18080/gsinit.php?dp=XIIIPS2US'
```

Compose starts PostgreSQL and the game service. The game service uses `network_mode: host`, so its listeners bind host ports directly and see players' real addresses; no game ports are published through Docker. Open the enabled games' ports in the host firewall. On a host with several addresses, set `TUBISOFT_BIND_IP` to the one Tubisoft owns; it replaces the Python deployment's `TUBISOFT_PUBLISH_IP`.

The game requires `/gsinit.php?dp=XIIIPS2US` on **TCP 80**. The bootstrap listens on `TUBISOFT_HTTP_BIND:TUBISOFT_HTTP_PORT`, by default loopback port 18080, so it can share an existing web server; add the location from [deploy/nginx-bootstrap.conf](deploy/nginx-bootstrap.conf) to the appropriate HTTP server.

Use the existing platform DNS/DNAS services when sharing a TSFP host. They are not included in this repository. Redirect `gsconnect.ubisoft.com` to Tubisoft's reachable address. Do not start a second listener on shared ports 53 or 443.

See [deployment and backup instructions](docs/deployment.md) and the [tester guide](docs/local-test.md) before inviting testers. An existing Python installation moves its accounts with a one-time import; follow [Moving from the Python service](docs/deployment.md#moving-from-the-python-service).

## Persistence and privacy

Accounts, friends, ignore lists, countries, title ladders, shared match results and the legacy router key live in PostgreSQL, in the `tubisoft-postgres` Docker volume. Passwords are salted scrypt hashes (N=16384, r=8, p=1), the same hashes the Python service stored, so imported accounts keep their passwords. The application does not store plaintext passwords, email addresses, or client IPs in the database. Room membership and handoffs are transient and reset on restart. PostgreSQL is published only on loopback.

The router key is generated on first start and reused afterward. Neither the key nor the database belongs in Git. Logs contain client IP addresses and account names; keep them as private as the database. Passwords, message text, keys and tickets are never logged. `TUBISOFT_LOG_LEVEL=debug` shows packet flows; see [logging](docs/logging.md). Tests create only synthetic accounts, in a memory store or a disposable test database.

```sh
umask 077
mkdir -p ../tubisoft-private-backups
docker compose exec -T postgres pg_dump -U tubisoft -d tubisoft -Fc > ../tubisoft-private-backups/tubisoft-YYYYMMDD.dump
```

Copy backups to private storage outside the host. Never use `docker compose down -v` unless intentionally deleting the database and key. [Backup and restore details](docs/deployment.md#backup-and-restore) include restoring into a clean database.

## Beta limits

- The original game requires obsolete RSA/Blowfish formats. Use a unique game-only password. Resource and authentication-attempt limits remain enabled; optional `TUBISOFT_ALLOWED_CIDRS` restrictions are available for private installations.
- Some handoffs still correlate by source IP and account name. Launcher login verifies its own account credentials and permits separate accounts sharing a public IP; simultaneous shared-NAT retail coverage and a complete session-token model remain follow-up work.
- XIII peer gameplay is direct UDP. GR2 uses a separate dedicated gameplay worker; an optional operator-managed relay can expose that worker. GR2 remote gameplay remains experimental. NAT discovery alone does not make every XIII host reachable.
- Invalid-login and duplicate-account failure replies, password-protected rooms, persistent rankings, and full SDK operation coverage remain incomplete. Failed operations can time out.
- Normal round-end readiness is handled by the game. Its disconnect UI can return to sign-in even when the GS connection remains alive. Long-duration sequence rollover and repeated-round testing remain beta work.

## Development

`scripts/go` runs the pinned Go toolchain in Docker, so no local Go install is needed. `scripts/test-postgres` starts a disposable, unpublished PostgreSQL container and runs `go test` against it (by default the storage and import packages).

```sh
scripts/go test ./...
scripts/test-postgres -race ./...
scripts/go vet ./...
python tools/publication_audit.py
```

The CI workflow checks formatting and module tidiness, runs vet and the race-detector tests against PostgreSQL, audits every tracked publication file, tests the research tools, validates the Compose files, builds the image and starts the Compose stack to check bootstrap replies. It does **not** deploy to a VPS automatically. The publication audit reports locations and categories without printing matched secrets; it is one review layer, not a universal secret detector. The [Go port note](docs/go-port.md) records what changed from the Python service.

Robin provides optional AI review through GitHub Actions. Configure repository Actions secrets
`LLM_API_KEY` (your provider key), `LLM_BASE_URL` (`https://openrouter.ai/api/v1`), and
`LLM_MODEL` (`openai/gpt-6-luna` for GPT Luna). New non-draft PRs from this repository
are reviewed automatically; a maintainer can comment `/robin` to review a fork PR or
request another pass, or `/summary` for an overview. Reviews are advisory and do not
replace CI or gameplay checks. The workflow pins Robin's implementation and reads PR
files without checking out or executing PR code; pushes alone do not request another review.

The [protocol implementation map](docs/games/xiii/network-protocol.md), [workflow analysis](docs/games/xiii/online-workflow.md), [crypto notes](docs/ubisoft-crypto-research.md), and [disc identity notes](docs/games/xiii/ps2-network.md) distinguish observed behavior from remaining hypotheses. Per-title notes are under `docs/games/<slug>/`. The research tools under `tools/` remain Python scripts, separate from the Go service, and Ghidra scripts are included; retail code, extracted scripts, captures, memory cards, and generated analysis are excluded. To analyze your own disc:

```sh
python tools/extract_disc.py '/path/to/discs/XIII (USA).iso'
python tools/extract_gr2.py '/path/to/discs/Ghost Recon 2 (USA).iso'
python tools/extract_187.py '/path/to/discs/187 - Ride or Die (USA) (En,Fr,Es).iso'
```

For missing platform-auth responses, the [DNAS preservation workbench](docs/dnas-preservation.md) recovers protected GR2 library code and provides private input extraction, replay inventory, transport and comparison tools. It does not yet derive an accepted GR2 response or change the running DNAS service.

Original project code is licensed under **GPLv3**. Referenced MIT code and the Go modules shipped in the image retain their [third-party notices](THIRD_PARTY_NOTICES.md). No game assets, DNAS replays, credentials, or personal deployment configuration are distributed.

## Shared match results

The optional [raw-stat ladder and result ingestion](docs/shared-ladder.md) reuse
the shared PostgreSQL accounts across titles and modes. Gameplay workers submit
authenticated, idempotent round reports to a loopback-only endpoint; open guest
play remains unranked. This feature is disabled by default.
