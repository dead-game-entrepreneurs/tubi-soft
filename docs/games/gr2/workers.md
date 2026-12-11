# Ghost Recon 2 worker integration

Tubisoft handles accounts and Ubisoft GS. The separate **gr2-dedicated-server**
project provides the independent Python gameplay worker and private owned-disc
preparation tools. Its historical PCSX2/native research tools are separate from
the beta runtime. No ISO, BIOS, generated ELF, asset cache or memory card is needed by
this service, and none belongs in its repository or Docker image.

Unmodified retail USA clients have played Assault on the independent worker.
The beta adds offline coverage for 28 map/mode combinations, objectives, combat,
results and repeated rounds. New maps, alternate modes and cross-map travel
still need retail acceptance; online bots have not been established. The
companion repository records gameplay evidence and remaining limitations.

## Enable GR2 and a worker

GR2 is enabled by default. Point the service at the worker's health directory
in `.env` and restart it:

```sh
TUBISOFT_GR2_WORKER_DIR=/path/to/private/worker-health
```

```sh
docker compose up -d --build
```

Compose mounts that directory read-only at `/run/gr2-worker` and sets
`TUBISOFT_GR2_WORKER_STATE=/run/gr2-worker/current.json`. Open TCP/UDP 30010,
TCP 30011 and UDP 30012 for GS in the host firewall; with host networking the
service binds them directly. Gameplay has a separate
UDP endpoint owned by the worker or its operator-managed relay. DNS still maps
`gsconnect.ubisoft.com` to the GS service; the bootstrap uses its advertised
address. Keep existing platform DNS/DNAS routing.

Mount only the health directory, read-only. UID 10001 must be able to traverse
that directory and read `current.json`. Do not mount the worker's private assets
or the directory containing service credentials. Only a trusted operator may
write this file: it controls the endpoint given to players.

## Worker state contract

`TUBISOFT_GR2_WORKER_STATE` selects the file. Without it, GR2 rooms stay disabled.
`internal/games/gr2/worker.go` (ported from the Python service's `gr2_worker.py`)
reads and validates it whenever the lobby looks up rooms, and the server also
polls it every second.
The producer atomically replaces a UTF-8 JSON document, at most 4096 bytes:

```json
{
  "schema": "tubisoft-gr2-worker-v1",
  "run_id": "0123456789abcdef0123456789abcdef",
  "updated": 1234567890.0,
  "ready": true,
  "map": "st01_map",
  "mode": "assault",
  "address": "192.0.2.10",
  "port": 3659,
  "capacity": 16,
  "players": 0,
  "description": "000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000"
}
```

The producer must set `ready` only after validating its prepared map, server
role, bound gameplay socket, advancing world tick and actual player counts.
The historical native adapter additionally validates original engine state.
`updated` is Unix wall-clock seconds; replace the example with current time.
The service removes a record older than five seconds or stamped in the future,
with `ready: false`, or with malformed fields, and ignores a file that is not a
regular file (a symbolic link or FIFO, for example) or is larger than 4096 bytes. A new 32-character hexadecimal
`run_id` replaces the previous room and notifies its members. Counts come from
the authoritative gameplay sessions; the worker is not a phantom player.

The 84-byte description is hexadecimal. The service clears password bytes and
fills the verified map selector, enabled mode and advertised IPv4 endpoint. The
mode field at `+0x2c`, consumed by native reader `0x3e3010`, accepts Assault=1
Onslaught=3 and Team Survival=4. Sabotage is disabled by the original map/mode
selector on every map. In this build,
field `0x48` must be zero for dedicated discovery; nonzero selects peer-owner
membership checks. This is separate from gameplay's `DEDICATED=1` role.

For a worker on another machine, the companion project's SSH bridge forwards
bounded gameplay datagrams and validated health. Its remote process stamps
health on receipt and advertises the relay's actual public endpoint. SSH host
verification and keys remain operator-managed. A broken bridge expires the
listing. The experimental TCP-backed tunnel can introduce head-of-line delay;
remote retail play and latency still require testing. Do not expose a LAN-only
endpoint or serve an unchanged snapshot as a live heartbeat.

## Join and lifetime

GR2 child-join success carries room ID plus an empty success-text field.
After player information, GS event 56 carries room ID, data, UDP port and public
and local addresses. The client then sends one-way operation 34 with its room
ID. Tubisoft validates this report and retains the GS connection without a
fabricated completion event. Worker expiry sends room removal while keeping
account sign-in alive. Protocol tests (`internal/games/gr2/worker_test.go`) cover listing, join, endpoint,
post-join heartbeat, worker restart and expiry.

At the observed round boundary, GR2 sends one-way operation 70 with its joined
room ID. The native call chain is `0x003de860` → `0x004c61e0` → `0x004d23a0`;
the SDK dispatcher at `0x004c8e70` has no operation-70 completion. Tubisoft
validates the report against this connection's dedicated GR2 room and retains
the GS session and room membership. Operation 8 remains the explicit leave.
Previously operation 70 fell through the unsupported-message path, closing
every reporting client's GS connection even though the gameplay worker stayed
alive. Regression tests cover simultaneous members, repeated reports,
heartbeat continuity and leave/rejoin. Retail continuation into a second round
still needs verification; this does not resolve native simulation performance.

Late one-way operations 34/70 for this authenticated connection's immediately
previous room are ignored after explicit leave, worker expiry or replacement.
They receive no invented ACK, create no membership and cannot displace a newly
joined room. This handles queued lifecycle reports racing room removal without
forcing account sign-in again. Unknown room IDs keep the existing rejection
path. Tests cover late reports before and after joining the replacement.

Ranks return empty tables using the requested query IDs unless the
experimental native adapter is enabled (see below). Friends,
complete ranking writes, all GS operations and normal retail game teardown
remain incomplete. This integration is an experimental beta, with gameplay
acceptance recorded separately from service tests.

## Match results

A worker can submit each finished round to the private results API
(`internal/service/results`), described in [the shared ladder notes](../../shared-ladder.md).
It is off unless `TUBISOFT_RESULTS_PORT` and `TUBISOFT_RESULTS_KEYRING` are set
in a private overlay; the keyring format is the one the Python service used.
The listener binds the host's loopback (`127.0.0.1`), so a worker on another
machine needs an authenticated tunnel to this host. Rounds land in the
`ladder_events` and `ladder_results` PostgreSQL tables. Current open worker
principals are guests, so their rounds are kept but unranked. Inspect a board
with:

```sh
docker compose exec game-service /tubisoft-admin ladder -product GHOSTRECON2PS2 -mode assault
```

`TUBISOFT_NATIVE_RANKINGS=1` in `.env` (Compose passes it through) separately enables the experimental populated
ranking reply built from that board; a retail client has not accepted one yet.

## Map updates on an existing worker

The worker schema accepts canonical `st01_map` through `st10_map`. The original
UI map table at `0x58bbf0` and settings producer at `0x478170` establish wire
field `+0x20` as the zero-based map selector (ST01=0, ST10=9). The UI object
has a four-byte prefix before the 84-byte description, so its `+0x24` is wire
`+0x20`. Dedicated travel
`0x3cf530` updates that selector in the same 84-byte description. The previous
assumption that this particular write selected a game mode was incorrect.

The relay must preserve the worker's actual map ID. A fresh heartbeat with the
same `run_id` updates both room info blobs in place; it retains the room ID and
members. Browser Refresh receives the updated selector. No account/session is
recreated for a map update. The gameplay worker still needs a validated prepared
world for each map; accepting a heartbeat is not a claim that all maps are ready.
The enabled mode slugs are `assault`, `onslaught` and `team-survival`; the title shown in the
browser follows the worker mode. A mode change with the same worker run ID
updates the title and mode bytes in place without discarding GS membership.
The adjacent description word `+0x30` is not established as another mode enum.
Non-Assault modes preserve that template word rather than copying the legacy
Assault adjustment into it. A fresh validated heartbeat is still required;
accepting a mode slug does not establish retail gameplay coverage.

Independent beta workers now advertise Assault (1), Onslaught (3) and Team
Survival (4). The original PS2 selector permits all three on ST01–09 and only
Team Survival on ST10; incompatible descriptions are rejected. Mode changes
update the same worker room without discarding GS membership. The unproven
neighboring description field remains unchanged for non-Assault modes.

## Stats

GR2's entry in the public [stats document](../../services/stats.md) lists the
worker's room, if any, as one lobby; without a worker directory it has none.
`LobbyCodec.RoomStats` reads the room's 84-byte description:

| Field | Value | Evidence |
| --- | --- | --- |
| `map` | `ST01`-`ST10` from the selector at `+0x20` (`map N` outside that range) | *Client:* UI map table `0x58bbf0` and settings producer `0x478170` (above). The in-game map titles are not located, so the stage IDs are used |
| `game_type` | Assault (1), Onslaught (3) or Team Survival (4) from the mode enum at `+0x2c` (`mode N` otherwise) | *Client:* reader `0x3e3010`; the names are the worker contract's mode slugs |
| `players`, `max_players` | the worker's `players` and `capacity` | the worker contract |
| `state` | `playing` while the worker reports at least one player, from when the count rose above zero; else `waiting` | Tubisoft's definition: a dedicated server runs its match whether or not anyone is on it |

`players_online` counts connected clients, one per source address and account
however many connections the client holds, and `players_in_lobbies` those of
them in a listed room ([rule](../../services/stats.md#building-the-document)).
Players on the dedicated server are counted in the room's `players` from the
worker's report, and in `players_in_lobbies` only when their GS session joined
the room.
