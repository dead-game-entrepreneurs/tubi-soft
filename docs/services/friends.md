# Friends

Package `internal/service/friends`. Index: [services](README.md).

## Role

In the original Game Service the **wait module** held a signed-in player's
persistent session; its friends service kept the friends list, presence,
instant messages and the ignore list. In Tubisoft the wait module is the
router's own listener: after the router's `4d` login sets `Session.User`, this
service answers the friends messages on that connection (and on lobby-server
connections, whose `d2` login also sets `Session.User`). It owns the signed-in
friends channels (one per account, with the address it connected from), the
stored friend lists of signed-in watchers, and presence derived from the
[lobby](lobby.md).

Friends lists, ignores and countries are stored globally (shared by every
title); channels and presence are per runtime and transient.

## Messages it owns

All plain except `62`. Every handler requires `Session.User`. "Full" means
`Options.Full`; "logged in" means this connection completed `4e`. Replies use
reply types `26` (success) and `27` (failure) with the request's type as the
first field. A malformed body (fails to decode) closes the connection; a
message that does not match the shape below passes, and with no other taker
closes it.

| Type | Taken when | Reply | Side effects |
| --- | --- | --- | --- |
| `4e` friends login | `[bin4, bin4]` | `26 [bin 4e]`; with Full, then one `4a` friend record per stored friend | Full: registers the friends channel before replying (so a message sent right after the reply is deliverable), binds it to the account it signed in under, remembers the list (read in turn with the account's friend adds and removes, so none is missed), pushes this player's presence to watchers. Marks the connection logged in. |
| `54` ignore list | empty, logged in | `26 [bin 54]`; with Full, then one `55 [name]` per stored ignore | |
| `5c` friends disconnect | empty | none | ends the friends channel (see close hook); the sign-in stays |
| `13` player info | one string | own name: `26 [bin 13, [id, name, "", "", country, "", ""]]` (country only with Full). Another name (Full only): the same for a lobby member or stored account, or `27 [bin 13, [bin4 0]]` | |
| `08` player search | Full, 7 strings | one `26 [bin 08, [name, u32 status, product]]` per match except the searcher (at most 20 searched), then `27 [bin 08, [u32 0x30]]` | |
| `4b` add friend | Full, logged in, `[name, group, bin4]` | `26 [bin 4b, name]` then a `4a` record; or `27 [bin 4b, [bin4 0]]` | stored and added to the watcher's list |
| `4c` remove friend | Full, logged in, `[name]` | `26 [bin 4c, name]` or `27 [bin 4c, [bin4 0]]` | |
| `58` message | Full, logged in, `[[1-20 recipient names], text]` | `26 [bin 58, first recipient]` when every recipient has a channel; else `27 [bin 58, [bin4 0, first undelivered]]`; an empty name counts as undelivered, but a non-empty missing name is reported first | pushes `65 [sender, text (at most 255 bytes), time]` to each recipient with a friends channel that does not ignore the sender (ignored ones are dropped silently) |
| `5b` peer message | Full, logged in, `[name, [bin4 length, bin data up to 256 bytes]]` | `26 [bin 5b, name]` when the recipient has a channel; else `27 [bin 5b, [bin4 0, name]]` | the recipient gets `5a [sender, [bin4 length, bin data]]`, unless it ignores the sender (then the sender is still told it was delivered). The game interprets the data: 187's friend request (sender `0x0036b594`, reply handler `0x0036c55c`, reader `0x0036bfec`), EiB's invitation and chat request. The data is not logged. |
| `4f` / `50` ignore add / remove | Full, logged in, `[name]` | `26 [op, [name]]` or `27 [op, [bin4 0, [name]]]` | stored |
| `62` profile update (encrypted) | six strings | `ProfileCountryUpdate`: stores field 5 as the country, `26 [bin 62]`. Otherwise with Full: `27 [bin 62]` (password change declined). Otherwise passes (closes). | |

The friend record (`4a`) is `[name, u32 status, group, bin4 0, bin4 0, product]`
with status and product from presence: a parent-lobby member's
`Options.Presence(inRoom)`; else 0 and `""` when the player has a friends
channel; else 1 (offline). Pushes go from module 1 to module 4.

## Configuration

`friends.Options`:

| Field | Effect |
| --- | --- |
| `Full` | enables everything beyond the basic login, empty ignore list, disconnect and own info: stored friends, presence pushes, messages, ignore add/remove and list entries, search, other players' info and the `62` decline |
| `ProfileCountryUpdate` | encrypted `62` is R6's personal-info update (country stored) |
| `PlayerInfoID func(name) string` | field 0 of player info; nil uses the name (EiB's IRC nick) |
| `Presence func(inRoom bool) (status int, product string)` | a lobby member's status; nil is 9 and the title's product in a room, 0 and `""` in the parent lobby |
| `Lists *friends.Lists` | the friends-list cache; `internal/server` creates one per process and gives it to every title; nil gives the title its own |

No environment settings.

## Title codec

No interface or `Base`: the hooks are the two functions above, with the
defaults given.

## Collaborators

| Direction | What |
| --- | --- |
| needs (`friends.Lobby`) | `LobbyMembers() []*lobby.LobbyMember`, through a lazy adapter in `title.Assemble` (friends is built before the lobby so its close hook runs first); a nil interface (not a typed nil pointer) for titles without a lobby |
| provides | `IsFriend(owner, target)` (`lobby.Friends`, operation 106), `SignedIn(user, address)` and `PlayerInfoID(name)` ([chat](chat.md)) |
| publishes | `friends.SignedOut` (case-folded account) when a channel ends |
| subscribes | `lobby.MemberChanged`: an announced member joining, moving, updating or leaving pushes its new record to watchers (Full) |
| per-session state | the logged-in flag (`service.State` key `friends`); service-wide map of channels; friends lists (watcher lists) are cached in the `Options.Lists` cache (one per process, shared by every title), kept while any title holds the account's friends channel. An account's list reads and writes run one at a time with their cache update, in storage commit order |
| close hook | if this session still holds its account's channel: forget the channel and list, publish `SignedOut`, push the offline presence. Runs before the lobby's. A reauthentication to another account does the same for the former account (reason `identity-changed`) on the connection's next friends message or at close; until then the former channel receives no messages or presence. |

## Titles using it

| Title | Options | Evidence |
| --- | --- | --- |
| `xiii` | `{}` (basic) | [XIII friends login](../games/xiii/network-protocol.md#friends-login-and-connection-liveness) |
| `gr2` | `{}` (basic) | |
| `r6` | `Full`, `ProfileCountryUpdate` | [friends list](../games/r6/network.md#friends-list), [messages and personal info](../games/r6/network.md#messages-and-personal-info), [country](../games/r6/network.md#country), [ignore list](../games/r6/network.md#ignore-list), [search](../games/r6/network.md#player-search-and-ladder-browsing) |
| `rod` | `Full` | |
| `bia` | `Full`; `Presence` is 8 and the product in the parent lobby, 9 and the product in a room (what JoinFriend needs); `62` is declined | [account changes](../games/bia/network.md#account-changes-0x62), [joining a friend](../games/bia/network.md#joining-a-friend-retail-run-9-then-static) |
| `eib` | as BiA plus `PlayerInfoID` = `ChatID`: `p` and eight base-32 characters of the folded name's SHA-256, the IRC nick | [EiB IRC chat](../games/eib/network.md#irc-chat) |

## Tests

`friends`: black-box suites in `tests/service/friends`.

```sh
scripts/go test ./tests/service/friends/...
```
