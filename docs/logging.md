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
| `warn` | Something an operator should look at: a client disconnected for not reading its replies, an IP throttled, a relay proof rejected, a configuration problem found at runtime. |
| `info` | One line per meaningful event (below). Never one per packet. |
| `debug` | Packet flows: every frame header, decoded message types with value shapes, each lobby subtype, host-channel and NAT datagrams, relay forwarding, retries and timers. |

Events logged at `info`:

- Startup: each title with its services and ports; each listener.
- Connections: opened (`conn`, `ip`, `port`, local port) and closed (`reason`, `duration`).
- Accounts: created, refused (`reason`); logins accepted or rejected (`reason`); throttling.
- Sign-in: router handoffs granted and redeemed; wait-module, lobby-server and launcher logins; heartbeats only at `debug`.
- Friends: friends sign-in and sign-out; friend added or removed; messages sent (recipients, not text); ignore list changes.
- Lobby: parent lobby joined or left; rooms registered, created, joined, left, removed (`room`); joins refused (`reason`).
- Matches: round started, results accepted or rejected, match recorded.
- Chat: chat sign-in and sign-out; channels joined.
- NAT and relay: lookups completed; relay leases opened and released.
- Dedicated servers: appeared, changed, disappeared.
- Results API: rounds recorded, conflicts.

## Fields

Use these keys consistently, so one player's session can be filtered end to end.

| Key | Meaning |
| --- | --- |
| `game` | title slug (every runtime line) |
| `conn` | short ID of a TCP connection; every line from that session carries it |
| `ip`, `port` | client address |
| `user` | account name as the client spelled it, once known; attached to the session's logger at login |
| `room`, `lobby`, `match` | lobby identifiers |
| `type` | GS message type, as `0x..` |
| `subtype` | lobby operation number |
| `reason` | why something was refused or closed |
| `err` | an error value |

The message (`msg`) is a short event name in lower case, such as `login accepted`
or `room removed`; details go in fields, not in the message text.

Services log through the session's logger (`Session.Log`), which already carries
`game`, `conn`, `ip` and `port` (and `user` after login), or through the
runtime's logger for events without a session.
