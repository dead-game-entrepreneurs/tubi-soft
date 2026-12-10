# Open beta deployment

Tubisoft is a Go service with a PostgreSQL database, run by Docker Compose. The
game service uses host networking; PostgreSQL runs in its own container with a
private volume by default, or on an [external server](#using-an-external-postgresql). The open beta accepts account creation and game connections from
any IPv4 address. Existing protocol limitations are documented in the README;
connection, resource and authentication-attempt limits remain enabled.

## Configuration

Copy `.env.example` to the ignored `.env`, set its permissions to 0600, and replace
its example values:

- `TUBISOFT_ADVERTISE_IP` must be the IPv4 address the games reach, not a wildcard.
- `COMPOSE_PROFILES=postgres` runs the bundled PostgreSQL. Leave it as it is
  unless you use an [external PostgreSQL](#using-an-external-postgresql). An
  `.env` written before this setting existed lacks the line: add it, or plain
  `docker compose up` starts the game service without its database (the deploy
  script, `bin/tubisoft` and `bin/backup` assume `postgres` when the line is
  missing).
- `POSTGRES_PASSWORD` is the database password. Compose passes it as
  `PGPASSWORD` beside a `TUBISOFT_DATABASE_URL` without a password, so any
  character works in it; the bundled database is reached on
  `127.0.0.1:${TUBISOFT_PG_PORT}` (default 55440). Startup gives up after one
  minute if the database or its migration lock is not ready; a URL that does
  not parse exits with `database configuration invalid`.
- `TUBISOFT_ALLOWED_CIDRS` defaults to `0.0.0.0/0` for open access. A private
  installation can set a comma-separated list of IPv4 CIDRs; router TCP
  connections and NAT discovery both use it.
- `TUBISOFT_GAMES` is unset by default, which enables every game. Set a
  comma-separated list of slugs to run fewer. See [ports](ports.md).
- `TUBISOFT_LOG_LEVEL` is `debug`, `info` (default), `warn` or `error`. `info`
  logs one line per meaningful event (connections, logins, lobby and match
  events); `debug` adds packet flows. See [logging](logging.md).

Configuration is validated before anything binds: a missing advertise address or
database URL, an unknown game slug or overlapping ports stop startup with a
`tubisoft: configuration:` message. Moving the files to another machine requires
its own environment and a fresh `POSTGRES_PASSWORD`.

## Listeners and ports

`game-service` runs with `network_mode: host`. NAT discovery, room records and
sign-in handoffs need each player's real UDP/TCP source address, which Docker's
port publishing can rewrite. With host networking no game ports are published;
the service binds them itself.

| Listener | Role | Binds |
| --- | --- | --- |
| TCP 80 | Retail bootstrap (`gsconnect.ubisoft.com/gsinit.php`) | The existing HTTP server; it forwards only `/gsinit.php` to the bootstrap listener. |
| TCP 18080 | Bootstrap listener, `/healthz` and the public [stats document](stats-api.md) `/api/v1/stats` | `TUBISOFT_HTTP_BIND:TUBISOFT_HTTP_PORT`, default `127.0.0.1:18080`. The HTTP server forwards only `/gsinit.php`; read the stats over loopback. |
| TCP/UDP 30000 | XIII router, lobby, host reliable UDP | `TUBISOFT_BIND_IP` |
| TCP 30001 | XIII launcher/registration | `TUBISOFT_BIND_IP` |
| UDP 30002 | XIII NAT discovery | `TUBISOFT_BIND_IP` |
| 30010-30053 | Other titles' router/launcher/NAT (and EiB chat TCP 30053), only when enabled | `TUBISOFT_BIND_IP`; see [the ports table](ports.md) |
| UDP 32000-32599 | Gameplay relay pools of the enabled peer-hosted titles (100 ports each; xiii 32000, r6 32200, bia 32300, rod 32400, eib 32500), on by default | `TUBISOFT_RELAY_BIND_IP` (default `TUBISOFT_BIND_IP`); see [ports](ports.md) and [the relay](services/relay.md) |
| TCP 8081 | Optional results API | Always `127.0.0.1`; see [shared ladder](shared-ladder.md) |
| TCP 55440 | Bundled PostgreSQL | Published on `127.0.0.1` only, for the game service and admin commands; absent with an external database |
| UDP 53 and TCP 443 | Existing DNS and DNAS | Reuse the platform setup; Tubisoft binds neither. |
| Host game UDP, commonly 7777 | Direct peer gameplay | Runs on the player PC/PS2, not the server. Guest ports may be dynamic. |

The bootstrap defaults to `127.0.0.1:18080`, the same address the Python
service's published port used, so [deploy/nginx-bootstrap.conf](../deploy/nginx-bootstrap.conf),
[deploy/nginx-tubisoft.conf](../deploy/nginx-tubisoft.conf) and the optional
[PHP bridge](../deploy/gsinit.php) keep working unchanged. (The binary's own
default is 8080; Compose sets 18080.) A standalone host without an HTTP server
could set `TUBISOFT_HTTP_BIND=0.0.0.0` and `TUBISOFT_HTTP_PORT=80`, but the
container runs as UID 10001 with every capability dropped, so binding port 80
needs privilege `compose.yaml` does not grant. That setup is untested; a small
nginx in front is the tested path.

Game listeners bind `TUBISOFT_BIND_IP`, default `0.0.0.0`. On a host with several
IPv4 addresses whose other addresses belong to other services using the same
port numbers, set it to the address Tubisoft owns. It replaces the Python
deployment's `TUBISOFT_PUBLISH_IP`, which chose the address Docker published on.

The container runs as UID/GID 10001 with a read-only root, no capabilities,
`no-new-privileges`, a process and memory limit, and bounded JSON logs. Logs
contain client IP addresses and account names, so a player's report can be
traced from connection to disconnect; keep them as private as the database and
do not publish them. Passwords, message text, keys and tickets are never logged.
`TUBISOFT_LOG_LEVEL=debug` shows packet flows. Event names and fields are in
[logging](logging.md).

Connection, concurrency and authentication-attempt limits apply per address, and
password hashing runs through a bounded semaphore. These do not replace firewall
rules. UDP host state and the NAT helper are bounded but do not implement every
original SDK reliability or error branch.

### Firewall

With host networking the game ports are ordinary host sockets, so the host
firewall (UFW, firewalld, nftables) and the provider firewall apply to them as
to any other service. Open each enabled title's TCP and UDP ports explicitly,
including the UDP relay pool of each enabled peer-hosted title (for example
32400-32499 for 187): the relay is on, and forced, by default so players
behind NAT and carrier-grade NAT can host (`adaptive` is an opt-in). `TUBISOFT_<SLUG>_RELAY_MODE=direct` disables a
title's relay for LAN testing only and logs a warning at startup.
This differs from the Python deployment, where Docker's published bridge ports
could bypass ordinary UFW input rules.

PostgreSQL is still a Docker-published port, but only on `127.0.0.1`, so it is
not reachable from other machines regardless of the firewall. Keep it on
loopback; do not change the binding to a public address. For an optional private
deployment, enforce any network allowlist both in the application
(`TUBISOFT_ALLOWED_CIDRS`) and at the firewall.

## Start and inspect

```sh
docker compose --env-file .env config --quiet
docker compose up -d --build
docker compose ps
docker compose logs --tail 100 game-service
curl --noproxy '*' 'http://127.0.0.1:18080/healthz'
curl --noproxy '*' 'http://127.0.0.1:18080/gsinit.php?dp=XIIIPS2US'
```

On first start the service applies database migrations and generates the 512-bit
router key, stored in the `router_keys` table and reused afterward. The startup
log has a `listener bound` line for each listener and a `title enabled` line for
each enabled game with its product, services and ports.

Use the existing HTTP server and [bootstrap location](../deploy/nginx-bootstrap.conf)
rather than replacing its configuration. Test the existing TSFP site and DNAS
afterward. Keep the existing TSFP DNS responder and add only the Ubisoft bootstrap
hostname to its redirect configuration. The operator must verify those
integration changes against the actual host before enabling them.

If the existing HTTP vhost redirects to HTTPS at server scope, use the separate
[Ubisoft HTTP vhost](../deploy/nginx-tubisoft.conf) for `gsconnect.ubisoft.com`;
adding a location underneath a server-level redirect is insufficient. The game
uses plain HTTP here. Both templates disable client-side keep-alive for this
response because XIII reads to EOF. Nginx's
[keepalive_timeout documentation](https://nginx.org/en/docs/http/ngx_http_core_module.html#keepalive_timeout)
explains the zero setting; closing only the upstream proxy connection does not
establish EOF for the client. Leave the existing HTTPS/DNAS stream routing intact.

A second emulator must resolve `gsconnect.ubisoft.com` to this service and
complete the existing DNAS path. PCSX2 DHCP DNS settings require automatic DNS in
the saved PS2 profile; see [the tester guide](local-test.md).

## Persistence

PostgreSQL holds accounts, friends, ignores, countries, title ladders, shared
match results and the router key, in the `tubisoft-postgres` volume (or the
external database). Rooms,
membership and handoffs are intentionally transient. Passwords use a per-account
random salt and scrypt with N=16384, r=8, p=1 and 32-byte output, unchanged from
the Python service. The account table stores case-folded and display names, the
salt and hash, creation time and last successful login time. It stores no email
or client address.

Never run `docker compose down -v` unless you intend to delete the database and
the router key.

## Using an external PostgreSQL

Tubisoft can use a database on another PostgreSQL server, for example the shared
server several revival services run on one host, instead of its bundled
container. It needs one database and a login role that owns it; no superuser,
extension or other database. Migrations create every table in that database's
`public` schema, so the database can hold nothing else of Tubisoft's own.

In `.env`:

```sh
COMPOSE_PROFILES=
TUBISOFT_DATABASE_URL=postgres://tubisoft@127.0.0.1:55430/tubisoft?sslmode=disable
POSTGRES_PASSWORD=<the tubisoft role's password>
```

- `COMPOSE_PROFILES=` (empty) leaves out the bundled `postgres` service; the
  game service's dependency on it is optional (Compose 2.20 or newer).
- `TUBISOFT_DATABASE_URL` names the server, role and database, without a
  password. Unset, it is the bundled server's
  `postgres://tubisoft@127.0.0.1:${TUBISOFT_PG_PORT}/tubisoft?sslmode=disable`.
  The game service uses host networking, so `127.0.0.1` is the host. Use a URL
  that both the service and `libpq` accept (no pool parameters): backups and
  restores pass it to `pg_dump`, `pg_restore` and `psql`.
- `POSTGRES_PASSWORD` carries the role's password in both modes and reaches
  every client as `PGPASSWORD`, never in the URL, argv or logs.

Backups, the deploy script's pre-deploy dump and restores then run in a
throwaway `postgres:18` client container, the Compose `pg-client` service, on
the host network with the game service's own URL and password; nothing is
installed on the host (see [Backup and restore](#backup-and-restore)).

### Moving an existing installation

Deploy this release with the bundled database first, so the deployed
`compose.yaml` knows the `pg-client` service. Then, with an empty database and
role on the external server, from `~/tubisoft-game-service`:

1. Take the deployment lock (`exec 9>shared/deployment.lock && flock 9` in a
   shell you keep open) and stop the game service: `bin/tubisoft stop game-service`.
2. Dump the bundled database: `bin/backup` (or the `pg_dump` command below).
   Note the archive's path.
3. Keep a copy of `shared/.env` (it holds the bundled `POSTGRES_PASSWORD`, which
   a rollback needs), then edit it as above.
4. Restore the dump from step 2 into the external database, from the same
   directory (the wrapper carries the deployed configuration):

   ```sh
   set -e
   dump=backups/<timestamp>/tubisoft.dump   # from step 2
   bin/tubisoft run --rm --no-deps -T pg-client pg_restore --list < "$dump" > /dev/null
   bin/tubisoft run --rm --no-deps -T pg-client sh -ec '
     pg_restore --no-owner -f /tmp/restore.sql
     psql -v ON_ERROR_STOP=1 --single-transaction -q -o /dev/null -d "$TUBISOFT_DATABASE_URL" \
       -c "DROP SCHEMA public CASCADE; CREATE SCHEMA public;" -f /tmp/restore.sql' < "$dump"
   ```
5. `bin/tubisoft up -d --no-build --wait game-service`, check the startup log
   and sign in with an existing account (the router key and accounts came
   across). Release the lock.
6. Stop the bundled container but keep its volume for a while as the rollback:
   `COMPOSE_PROFILES=postgres bin/tubisoft stop postgres`.

To roll back, stop the game service, put back the copy of `shared/.env` from
step 3 (`COMPOSE_PROFILES=postgres`, no `TUBISOFT_DATABASE_URL`, and the bundled
`POSTGRES_PASSWORD`; Compose refuses to start without a password, and the
bundled server rejects the external one), and run `bin/tubisoft up -d --no-build
--wait`. Anything written to the external database since the move is lost.

## Backup and restore

Back up with `pg_dump` in custom format. It is consistent while the service runs.
With the bundled database:

```sh
umask 077
mkdir -p ../tubisoft-private-backups
docker compose exec -T postgres pg_dump -U tubisoft -d tubisoft -Fc \
  > ../tubisoft-private-backups/tubisoft-YYYYMMDD.dump
docker compose exec -T postgres pg_restore --list \
  < ../tubisoft-private-backups/tubisoft-YYYYMMDD.dump > /dev/null
```

The second command checks that the archive is readable. Keep the backup
directory outside the checkout with mode 0700 and store a copy off-host. The dump
contains password hashes and the router key; it never belongs in a release
archive. `pg_dump` replaces the Python service's `tubisoft-admin backup`, which
was not ported.

To restore, stop the game service, recreate the database empty and restore into
it:

```sh
set -e
dump=../tubisoft-private-backups/tubisoft-YYYYMMDD.dump
docker compose stop game-service
docker compose exec -T postgres pg_restore --list < "$dump" > /dev/null
docker compose exec -T postgres dropdb -U tubisoft --if-exists tubisoft
docker compose exec -T postgres createdb -U tubisoft tubisoft
docker compose exec -T postgres pg_restore -U tubisoft -d tubisoft --no-owner \
  --exit-on-error --single-transaction < "$dump"
docker compose up -d game-service
```

`set -e` stops at the first failure, so the game service stays stopped if the
archive is unreadable or the restore fails; it would otherwise migrate the empty
database and create a new router key.

With an [external PostgreSQL](#using-an-external-postgresql), the same steps run
in the `pg-client` container as the service's own role. The role cannot drop
and recreate its database, so the restore replaces the `public` schema instead,
in one transaction with the archive:

```sh
docker compose run --rm --no-deps -T pg-client \
  sh -c 'exec pg_dump -d "$TUBISOFT_DATABASE_URL" -Fc' > ../tubisoft-private-backups/tubisoft-YYYYMMDD.dump
docker compose run --rm --no-deps -T pg-client pg_restore --list \
  < ../tubisoft-private-backups/tubisoft-YYYYMMDD.dump > /dev/null
```

```sh
set -e
dump=../tubisoft-private-backups/tubisoft-YYYYMMDD.dump
docker compose stop game-service
docker compose run --rm --no-deps -T pg-client pg_restore --list < "$dump" > /dev/null
docker compose run --rm --no-deps -T pg-client sh -ec '
  pg_restore --no-owner -f /tmp/restore.sql
  psql -v ON_ERROR_STOP=1 --single-transaction -q -o /dev/null -d "$TUBISOFT_DATABASE_URL" \
    -c "DROP SCHEMA public CASCADE; CREATE SCHEMA public;" -f /tmp/restore.sql' < "$dump"
docker compose up -d game-service
```

`pg_restore` first writes the whole restore as SQL to the container's private
`/tmp` (a tmpfs that goes with it), so an unreadable or truncated archive stops
before anything is dropped. `psql` then runs the schema reset and that SQL in
one transaction: an error rolls it all back, leaving the database as it was.

Restoring replaces every newer write; take an additional backup first if the
current database accepted accounts or results. Test restoration on an isolated
stack before relying on a backup.

`tubisoft-admin ladder -product X [-mode Y]` is still available for private
inspection of the shared result board:

```sh
docker compose exec game-service /tubisoft-admin ladder -product GHOSTRECON2PS2
```

## Moving from the Python service

The Python service kept `accounts.sqlite3` and `router-private.pem` in the
`tubisoft_tubisoft-state` volume. `tubisoft-import-sqlite` copies them into
PostgreSQL once. Plan a short outage: the old service must be stopped while the
import reads the database. Do these steps in order.

1. **Record what is running.** Note the deployed Git revision and image ID, keep
   the old `.env` privately, and tag the old image for rollback. The Python
   image is `tubisoft-game-service:beta`; the Go image is
   `tubisoft-game-service:local`, so building does not overwrite it.

   ```sh
   docker image tag tubisoft-game-service:beta tubisoft-game-service:python-rollback
   ```

2. **Take a SQLite snapshot while the old service still runs.** From the old
   checkout, before updating it:

   ```sh
   mkdir -m 700 -p ../tubisoft-private-backups
   docker compose exec game-service tubisoft-admin backup \
     --database /state/accounts.sqlite3 --output /state/backups/accounts-YYYYMMDD.sqlite3
   docker compose cp game-service:/state/backups/accounts-YYYYMMDD.sqlite3 ../tubisoft-private-backups/
   ```

3. **Stop the Python container.** SQLite keeps recent commits in its WAL file;
   stopping the writer makes the database file and its sidecars consistent and
   keeps new accounts from arriving during the import.

   ```sh
   docker compose stop game-service
   ```

4. **Archive the whole old volume** while it is stopped, and keep it untouched
   afterward; it is the rollback target.

   ```sh
   docker run --rm -v tubisoft_tubisoft-state:/state:ro \
     -v "$(realpath ../tubisoft-private-backups)":/backup alpine \
     tar -C /state -czf /backup/tubisoft-state-YYYYMMDD.tar.gz .
   ```

5. **Update the checkout and `.env`.** Check out the Go revision. Compare `.env`
   with the new `.env.example`: add `POSTGRES_PASSWORD`; rename
   `TUBISOFT_HTTP_PUBLISH_PORT` to `TUBISOFT_HTTP_PORT` (keep 18080 so the
   reverse proxy needs no change); replace `TUBISOFT_PUBLISH_IP` with
   `TUBISOFT_BIND_IP` (left unset, the game listeners and relay pools bind every
   IPv4 interface, where the old Compose file published on one address); remove `TUBISOFT_HOST_ALIAS` and `TUBISOFT_STATE_DIR`.
   For 187, rename `TUBISOFT_ROD_RELAY_ADVERTISE_IP` and
   `TUBISOFT_ROD_RELAY_BIND_IP` to `TUBISOFT_RELAY_ADVERTISE_IP` and
   `TUBISOFT_RELAY_BIND_IP` (now shared by every title), and note that its pool
   moved from UDP 30400-30431 to 32400-32499; its default mode is still the
   forced `relay`, now the default for every peer-hosted title
   ([go-port](go-port.md)).
   Open the enabled game ports in the host firewall (see [Firewall](#firewall)).

6. **Build the image and start only PostgreSQL**, so no game service creates
   accounts or a router key first:

   ```sh
   docker compose build
   docker compose up -d postgres
   ```

7. **Run the import:**

   ```sh
   docker compose run --rm import
   ```

   The `import` service (a Compose profile, so `up` never starts it) mounts
   the old volume (`tubisoft_tubisoft-state`; if the Python stack ran under
   another Compose project name, prefix the command with
   `TUBISOFT_IMPORT_VOLUME=<project>_tubisoft-state`) and runs
   `/tubisoft-import-sqlite -sqlite /state/accounts.sqlite3 -router-key
   /state/router-private.pem`. The importer opens SQLite read-only (SQLite may
   still create its `-shm` sidecar, so the volume is mounted writable) and checks
   its integrity and account schema. It migrates PostgreSQL and **refuses if the
   database already has any account**. It then copies, in one transaction,
   accounts (stored `name_key` values and scrypt hashes verbatim), friends,
   ignores, countries, the R6, Brothers in Arms and Earned in Blood ladders
   (`r6_ladder`, `bia_ladder`, `eib_ladder`, `eib_skirmish`), the shared match
   results (`ladder_events`, `ladder_results`) and the router key, and checks
   each table's row count against the source. A failure leaves PostgreSQL
   unchanged. It prints only a count per table (`absent` for tables the Python
   service had not created yet) and `imported` for the router key; no names or
   secrets.

8. **Start the game service and verify.**

   ```sh
   docker compose up -d game-service
   docker compose logs --tail 50 game-service
   curl --noproxy '*' 'http://127.0.0.1:18080/healthz'
   curl --noproxy '*' 'http://127.0.0.1:18080/gsinit.php?dp=XIIIPS2US'
   ```

   Then sign in from a retail client with an account created before the move.
   That proves the password hashes and name keys came across. The service now
   uses the imported router key, the same one the Python service used. If the
   game service was started before the import by mistake, it generated its own
   key; the import replaces it in the database, so restart `game-service`
   afterward.

9. **Back up the new database** with `pg_dump` as above, and keep the old volume
   and archive until the Go service has run for a while.

**Rollback.** Stop the Go service (`docker compose stop game-service`), check out
the old revision, restore the old `.env` kept in step 1 (the old Compose file
reads `TUBISOFT_PUBLISH_IP` and `TUBISOFT_HTTP_PUBLISH_PORT`, not the new
names), and start the old image against the untouched old volume, for
example with the old checkout's `docker compose up -d --no-build game-service`
(retag `tubisoft-game-service:python-rollback` as `tubisoft-game-service:beta`
if needed). PostgreSQL can be left running or stopped; the old Compose file does
not use it. The old service sees the volume as it was at step 3: accounts,
friends and ladder results created after the cutover are lost. Re-importing
later requires an empty PostgreSQL database.

## Updating and rollback

The repository includes CI for tests, publication audit, image build and a
Compose startup check. Each push to `main` that passes it is deployed
automatically; nothing else on the host (TSFP, DNS/DNAS, the HTTP proxy) is
touched.

### Automatic deployment

[`.github/workflows/deploy.yml`](../.github/workflows/deploy.yml) runs when
"Test and audit" succeeds on a push to `main`. In the `production` environment
(restricted to `main`) it streams `git archive` of that revision over SSH with a
key that may run only [`deploy/tubisoft-deploy`](../deploy/tubisoft-deploy):

1. accept only `deploy <40-hex revision>`, under `shared/deployment.lock`;
2. refuse archive paths that are absolute or contain `..`, and unpack the
   revision into `releases/<revision>`;
3. validate the Compose configuration and build `tubisoft-game-service:<revision>`;
4. start PostgreSQL if it is stopped and take this deployment's own `pg_dump` into
   `backups/pre-deploy-<timestamp>-<revision>/tubisoft.dump`, printing its path
   (migrations cannot be undone by an older image). It starts and dumps
   PostgreSQL with the deployed release's Compose file, before any change the
   candidate makes to it. With an external database (the deployed release lists
   no `postgres` service) it dumps through the `pg-client` container instead.
   Only a host's first deployment, with no `current` release and no PostgreSQL
   volume, skips it;
5. tag the running image `:rollback`, make the new one `:local`, and
   `docker compose up -d --no-build --wait` with the release's `compose.yaml`
   and the host's `shared/compose.go-local.yaml`;
6. if the service does not become healthy within 120 s, retag `:rollback` and
   bring the previous release back up (after a migration this fails; restore the
   dump from step 4 as below); on success, point `current` at the release.

To restore after a failed migration, use `bin/tubisoft`, which carries the
project name, environment file and overlay (bare `docker compose` does not), and
the pre-deploy dump that the failed deployment printed (and named in its
rollback message). The daily `bin/backup` archives (`backups/<timestamp>/`) may
have been taken after the migration, so do not pick the newest of those:

```sh
dump=backups/pre-deploy-<timestamp>-<revision>/tubisoft.dump  # from the deploy's output
cd ~/tubisoft-game-service && bash -euo pipefail -s "$dump" <<'RESTORE'
# A child shell: the lock and any error end with it.
dump=$1
exec 9>shared/deployment.lock && flock 9   # no deployment can start meanwhile
readlink current                           # the release the dump belongs to
bin/tubisoft stop game-service
# Recreate PostgreSQL from the current release (a failed rollback may have left the
# candidate's container) and check it holds the expected volume before dropping anything.
bin/tubisoft up -d --no-build --wait postgres
test "$(docker inspect -f '{{range .Mounts}}{{.Name}} {{end}}' tubisoft-postgres-1)" = "tubisoft_tubisoft-postgres "
bin/tubisoft exec -T postgres pg_restore --list < "$dump" > /dev/null
# exec reads stdin, which here is this script: give each exec its own input.
bin/tubisoft exec -T postgres dropdb -U tubisoft --if-exists tubisoft < /dev/null
bin/tubisoft exec -T postgres createdb -U tubisoft tubisoft < /dev/null
bin/tubisoft exec -T postgres pg_restore -U tubisoft -d tubisoft --no-owner \
  --exit-on-error --single-transaction < "$dump"
bin/tubisoft up -d --no-build --wait --wait-timeout 120 game-service
rm -f shared/recovery-required             # allow deployments again (only once healthy)
RESTORE
```

with `current` and the `:local` image pointing at the release that matches the
dump (the previous release's image is `tubisoft-game-service:rollback`). With an
external database, replace the lines from `bin/tubisoft up -d --no-build --wait
postgres` through the last `pg_restore` with the external restore:

```sh
bin/tubisoft run --rm --no-deps -T pg-client pg_restore --list < "$dump" > /dev/null
bin/tubisoft run --rm --no-deps -T pg-client sh -ec '
  pg_restore --no-owner -f /tmp/restore.sql
  psql -v ON_ERROR_STOP=1 --single-transaction -q -o /dev/null -d "$TUBISOFT_DATABASE_URL" \
    -c "DROP SCHEMA public CASCADE; CREATE SCHEMA public;" -f /tmp/restore.sql' < "$dump"
``` The
restore holds the deployment lock for exactly as long as the child shell runs,
so no deployment can change the image or release meanwhile, and the lock is
released when it finishes or fails. A failed deployment whose rollback did not come up healthy
writes `shared/recovery-required`, naming its dump; until that file is removed
the deploy script refuses every revision, and pre-deploy dumps are pruned
(keeping the ten newest) only after a successful deployment.

A deploy that changes the image restarts the game service, which disconnects
everyone signed in; XIII hosts and 187 players should restart the game before
playing again (see the titles' connectivity notes). Merge when a restart is
acceptable.

The host layout is `~/tubisoft-game-service/{releases/<revision>, current, shared/.env,
shared/compose.go-local.yaml, bin/tubisoft, bin/backup, backups/}`, where
`bin/tubisoft` ([deploy/tubisoft](../deploy/tubisoft)) runs `docker compose --project-name tubisoft --env-file shared/.env
-f current/compose.yaml -f shared/compose.go-local.yaml` and `bin/backup`
([deploy/tubisoft-backup](../deploy/tubisoft-backup)) keeps fourteen daily
`pg_dump` archives in `backups/<timestamp>/` (cron), from the bundled or the
external database. To set it up on a new host, as the
deploy user (who must be in the `docker` group):

1. Create the layout: `mkdir -m 700 -p ~/tubisoft-game-service/{releases,shared,bin,backups}`.
2. Write `shared/.env` (mode 0600, as under [Configuration](#configuration)) and
   `shared/compose.go-local.yaml` (at least `services: {}`; racknerd keeps a
   larger log rotation for debug logging there).
3. Install `deploy/tubisoft` as `bin/tubisoft` and `deploy/tubisoft-backup` as
   `bin/backup` (mode 0700), and the daily cron for `bin/backup`.
4. Install `deploy/tubisoft-deploy` as root-owned `/usr/local/sbin/tubisoft-deploy`.
5. Deploy the first revision once by hand with the manual command below, so that
   `current` exists and PostgreSQL is initialized (or imported, as under
   [Moving from the Python service](#moving-from-the-python-service)).
6. Add a dedicated ed25519 key to the deploy user's `authorized_keys` as
   `restrict,command="/usr/local/sbin/tubisoft-deploy" <key>`, and set the
   `production` environment secrets `TUBISOFT_DEPLOY_KEY` (the private key),
   `TUBISOFT_KNOWN_HOSTS` (the host's verified `known_hosts` lines),
   `TUBISOFT_RACK_HOST` and `TUBISOFT_RACK_USER`.

The workflow also skips a revision that is no longer the tip of `main` when its
turn comes, so a push whose CI finishes late cannot replace a newer deployment. A manual deploy is the same
command over a normal SSH session:
`git archive <revision> | ssh host 'SSH_ORIGINAL_COMMAND="deploy <revision>" /usr/local/sbin/tubisoft-deploy'`.

Migrations run at startup, each in its own transaction under an advisory lock.
An older binary refuses a database migrated by a newer one, so rolling back
across a schema change means restoring the pre-upgrade dump into a fresh
database together with the old image. A release without a schema change can be
rolled back by restoring the image and configuration alone.

For a shared VPS, first inspect current listeners, container names,
memory/disk headroom, firewall, HTTP proxy and DNS backend. Reserve Tubisoft's
ports and a separate Compose project. Do not restart TSFP, replace DNS/DNAS,
alter existing databases or copy its credentials into Tubisoft. Separate-network
peer gameplay is still a beta acceptance test even if all service ports respond.

## Publication boundary

Only source, synthetic tests, deployment templates, tooling and sanitized
research notes belong in Git. `work`, database dumps and SQLite snapshots,
`.env`, keys/certificates, captures/logs, disc/overlay contents, memory cards and
generated disassembly/decompilation stay private. `.dockerignore` admits only the Go
module files, `cmd/`, `internal/` (without test fixtures) and the license files
to the build context. Run `python tools/publication_audit.py --git`
in the clean publication checkout before each push. Review the staged file list
and the commit's author identity too.

## Optional match results

See [shared-ladder.md](shared-ladder.md) before enabling private worker ingestion
or experimental populated ranking replies. The result tables live in the same
PostgreSQL database and its backup; no new public port or tester restriction is
needed. `compose.yaml` leaves ingestion disabled, and current open GR2 worker
principals remain guests until a verified account handoff is implemented.
