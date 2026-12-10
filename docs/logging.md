# Logging

Tubisoft writes structured JSON logs (`log/slog`) to stdout. The default level is
meant to be left on in production and still be enough to investigate a player's
report: who connected, from where, what they did and why it ended. Packet-level
detail is one setting away.

`TUBISOFT_LOG_LEVEL` selects `debug`, `info` (default), `warn` or `error`.

Logs contain client IP addresses and account names. Treat them like the
database: keep them private. Passwords, message text, profile fields other than
the country, keys and tickets are never logged at any level.

## Levels

| Level | Use it for |
| --- | --- |
| `error` | A service failed or stopped: a listener died, the database was unreachable, a migration or startup step failed. |
| `warn` | Something an operator should look at: a client disconnected for not reading its replies, an IP throttled, relay capacity exhausted, conflicting worker results, a configuration problem found at runtime. |
| `info` | One line per meaningful event (below). Never one per packet. |
| `debug` | Packet flows: every frame header, decoded message types with value shapes, each lobby subtype, host-channel and NAT datagrams (including rejected host messages, `host message rejected`), relay forwarding, retries and timers. Relay: every forwarded packet (`relay packet forwarded`), packet held until the return path opens, held packets flushed or expired, send failures, every drop with its `reason` (`no-lease`, `unconfirmed-destination`, `too-large`, `destination-gone`, `unknown-source`, `ambiguous-source`, `not-same-room`, `rate-limit`, `startup-queue-full`), and per relay port a `relay traffic` summary each minute (packets, bytes, drops). |

Events logged at `info`:

- Startup: each title with its services and ports; each title's `connectivity` (mode, relay address and pool; `direct` is logged at `warn`); each listener.
- Connections: opened (`conn`, `ip`, `port`, `listener`, `local_port`) and closed (`reason`, `duration_ms`).
- Accounts: created, refused (`reason`); logins accepted or rejected (`reason`). Throttling is logged at `warn`.
- Admission: `connection refused` at `warn` (`ip`, `listener`, `reason`: `address not allowed`, `connection limit`, `per-address connection limit` or `connection attempt rate`) on the router, launcher and chat listeners, at most once per IP per minute.
- Sign-in: router handoffs granted and redeemed; wait-module, lobby-server and launcher logins; heartbeats only at `debug`.
- Friends: friends sign-in and sign-out; friend added or removed; messages sent (recipients, not text); ignore list changes.
- Lobby: parent lobby joined or left; rooms registered, created, joined, left, removed (`room`); joins and registrations refused (`reason`); host-channel logins accepted or rejected and host sessions ended (`reason`).
- Matches: round started, results accepted or rejected, match recorded.
- Chat: chat sign-in and sign-out; channels joined.
- NAT and relay: lookups completed; relay leases opened, confirmed, held pending and released; relay proofs rejected (usually a harmless client race) and, in forced mode, NAT proofs declined (no address reply); adaptive rooms relayed after a direct failure.
- Dedicated servers: appeared, changed, disappeared.
- Results API: rounds recorded or rejected (conflicting reports are `warn`).

The public stats document (`/api/v1/stats`) logs nothing above `debug`: each
request is a `stats served` line at `debug`, and a document that cannot be built
is `stats not built` at `warn`.

## Fields

Use these keys consistently, so one player's session can be filtered end to end.

| Key | Meaning |
| --- | --- |
| `game` | title slug (every runtime line) |
| `conn` | short ID of a TCP connection; every line from that session carries it |
| `ip`, `port` | client address (other ports get their own keys: `local_port`, `game_port`, `relay_port`) |
| `user` | account name as the client spelled it, once known; attached to the session's logger at login |
| `room`, `lobby`, `match` | lobby identifiers (`room` is a number, `lobby` a string as the protocol sends it) |
| `owner`, `players` | a room's owner account and the player names in it |
| `role` | lobby login as `host` or `client` |
| `type` | GS message type, as `0x..` |
| `subtype` | lobby operation number |
| `reason` | why something was refused or closed |
| `via` | which login path: `router`, `launcher` or `proxy` |
| `service`, `listener` | handoff target or listener name |
| `friend`, `player`, `to` | the other account in friends, ignore and message events (`to` lists recipients) |
| `channel` | chat channel |
| `duration_ms` | how long a connection lasted |
| `err` | an error value |

The message (`msg`) is a short event name in lower case, such as `login accepted`
or `room removed`; details go in fields, not in the message text.

Services log through the session's logger (`Session.Log`), which already carries
`game`, `conn`, `ip` and `port` (and `user` after login), or through the
runtime's logger for events without a session.
