# Chat (IRC)

Package `internal/service/chat`. Index: [services](README.md).

## Role

The original Game Service ran an **IRC** server for in-game chat. Brothers in
Arms: Earned in Blood uses it to carry lobby invitations between friends, so
Tubisoft serves a small IRC subset on the title's chat port. It is not a GS
message service: each packet is one RFC 1459 line in a GS Blowfish payload
under a fixed key, after a 2-byte big-endian length, and every server line ends
with CRLF and a NUL. Only players signed in to the [friends](friends.md)
service, from the same address, may log in, and only with their own IRC ID.
Logs never carry names or text.

## Connection flow

| Client line | Server behavior |
| --- | --- |
| `NICK <nick>` then `USER <sdk> +i 0 :<username>` (either order) | when both have arrived: the nick must match `[A-Za-z][A-Za-z0-9]{0,8}`, equal (case-folded) the friends service's `PlayerInfoID(username)`, and the username must have a friends channel from this address. Accepted: `:tubisoft 001 <nick> :Welcome to Tubisoft chat`; a previous session with the same nick is replaced. Refused: `ERROR :Closing link (tubisoft: not signed in)` and close. Full (256 clients): `ERROR ... full` and close. |
| other commands before login | ignored |
| `PING [token]` | `:tubisoft PONG tubisoft :<token>` |
| `PONG`, `PASS`, `MODE` | accepted, nothing done (the client sends `MODE <nick> +i` after 001) |
| `JOIN #a,#b` | up to 4 channels per line and per client; names match `#[A-Za-z][A-Za-z0-9.]{0,39}`; members get `:<nick>!<nick>@tubisoft JOIN :#chan`; a fifth channel gets numeric 405 |
| `PART #chan [:msg]` | members get `PART` with the message (at most 400 bytes) |
| `PRIVMSG #chan :text` | delivered to the channel's other members if the sender is in it |
| `PRIVMSG <nick> :text` | delivered unless the recipient ignores the sender (silently withheld); an offline or unknown nick gets numeric 401. The ignore lookup runs with the state lock released; a store error closes the sender. |
| `QUIT` | close |

Every command after login (except `QUIT`) first re-checks the friends channel;
if it ended or moved, the client gets `ERROR :Closing link (tubisoft: signed
out)` and is closed. Limits: line 510 bytes, packet 514 bytes, 30 lines per
10 s, 64 KiB of unsent output (overflow disconnects), a `PING` after 120 s idle
and close after a second idle period.

## Configuration

`chat.New(rt, friends, access)` has no options. `internal/server` starts it
when the title sets `title.Services.Chat` **and** its chat port is not 0;
starting chat without the friends service is a configuration error.

| Setting | Effect |
| --- | --- |
| `title.Services.Chat` | composes the service |
| `game.Info.ChatPort` | default port (EiB: 30053); 0 means no chat port |
| `TUBISOFT_<SLUG>_CHAT_PORT` | overrides the port (only read when `ChatPort` is set) |
| `TUBISOFT_BIND_IP` | listener address |
| `TUBISOFT_ALLOWED_CIDRS` and the connection limits | applied through the access policy (`Access.Acquire`) |

## Title codec

None: chat is enabled or not. The nick rule comes from the friends service's
`PlayerInfoID` hook.

## Collaborators

| Direction | What |
| --- | --- |
| needs (`chat.Friends`) | `SignedIn(user, address)`, `PlayerInfoID(name)`; `Runtime.Store` for `Ignoring` (nil skips the check) |
| subscribes | `friends.SignedOut`: every chat session of that account gets the signed-out error and is closed |
| state | client and channel tables guarded by `Runtime.Mu`; writes go through a bounded per-client queue, never under the lock |
| close hook | none on GS sessions; a chat connection's own end sends `QUIT :Quit` to its channels' members |

## Titles using it

| Title | Composition | Evidence |
| --- | --- | --- |
| `eib` | `Chat: true`; `game.Info.ChatPort` 30053 and the `IRCIP0`/`IRCPort0` bootstrap keys; nicks are the friends service's `ChatID` | [EiB IRC chat](../games/eib/network.md#irc-chat) |
| others | not composed | |

## Tests

`internal/service/chat/chat_test.go` (packet format, a lobby invitation
between signed-in friends, reconnect, access policy) and `dispatch_test.go`
(re-checks after sign-out, backlog overflow, idle ping and close):

```sh
scripts/go test ./internal/service/chat/...
```
