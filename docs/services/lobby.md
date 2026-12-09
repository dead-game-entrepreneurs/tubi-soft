# Lobby

Package `internal/service/lobby`. Index: [services](README.md).

## Role

The ubi-gs wiki's **Lobby** server is matchmaking: a directory of parent
lobbies (the title's "folders"), the game rooms players host in them, and the
membership and join handshake that ends with peers connecting directly. In
Tubisoft the lobby server shares the router's listener. The lobby service owns
the lobby-server login (`d2`), every lobby operation (`d1`), the launcher's
room registration (`d5`) and parent groups (`d9`), and the transient state:
rooms (hosted and dedicated), parent-lobby members and per-connection joins.
Titles supply a `Codec` for their record layouts and pick behaviors through
`Options`; [match](match.md), the [host channel](hostchannel.md), the
[relay](relay.md) and [friends](friends.md) plug in through small interfaces.

## Messages it owns

All plain. Replies to `d1` operations use reply type `d1`; pushes are `d1`
from module 2 to module 4. `Success(subtype, values...)` is the lobby success
envelope `["38", [subtype, values...]]`; `["39", ["24", [...]]]` is a join
failure.

| Type | Taken when | Reply | Closes when |
| --- | --- | --- | --- |
| `d2` lobby-server login | non-empty, at least 2 fields, `[user, room or lobby, ...]` with field 1 a string or binary | `26 ["210", [field 1]]`; sets `Session.User`, marks the connection lobby-logged-in and resets its parent join | 2 fields (host login) without `Rooms`, more fields (discovery login) without `Discovery`/`Rooms`; the connection is already signed in as a different account (`lobby login rejected`, reason `account-change`, checked case-insensitively before the handoff is consumed); no router handoff for this IP and user (consumed); host login: room ID not decimal or not this owner's pending/active room |
| `d9` launcher groups | **launcher listener**, `Session.Account` set, 2 strings | `26 [bin d9, [Codec.LauncherGroups()...]]` | the codec errors (default: unsupported) |
| `d5` launcher registration | launcher listener, `Session.Account` set, non-empty | `26 [bin d5, [WaitHost, WaitPort, room ID, ""]]`; grants a handoff for this IP and account until the room's pending deadline (120 s) | a `LobbyCreate` title (`room registration rejected`, reason `lobby-created-rooms`, before registering or granting a handoff: its rooms come from operation 12 and no host login could redeem a launcher room); `Register` refuses it (no `Rooms`, codec error, wrong product, owner already has an active room) |
| `d1` lobby operation | `Session.User` set, body `[subtype (1-3 digits), [values...]]` | per subtype, below | per subtype, below; any operation not taken |

A successful `d2` host login (2 fields) activates the owner's registered room
and binds this connection as a host connection of it. The login redeems the
handoff first; if `Activate` refuses (not the owner, or a forced relay without
the owner's lease) the connection closes (`lobby login rejected`, reason
`not-room-owner`).

### `d1` subtypes, in dispatch order

First a gate: subtypes 21, 3, 9, 8, 23 and a parent-lobby 42 (joined a parent,
no room) need `Discovery` or `Rooms`; every other subtype needs `Rooms`.
Failing the gate closes the connection as unsupported. Then the first matching
row handles the request:

| # | Subtype and condition | Behavior and reply |
| --- | --- | --- |
| 1 | 21 discovery login | `Codec.DiscoveryLogin(values)`; `["38", ["21"]]`, then `["53", ["1", "256", ["0"], [one parent record per Codec.LobbyIDs()]]]` |
| 2 | 109, `ProductRoomCatalog` | `Codec.RoomCatalog(values)`; `["53", ["1", "256", ["0"], [parent "1", every active room]]]` (187 clears its folder list first) |
| 3 | 3 with `values[0] == "1"` (lobby-server address) | grants a 120 s handoff for this IP and user; `["38", ["3", ["1", WaitHost, WaitPort]]]` |
| 4 | 9 with `values[0]` one of `Codec.LobbyIDs()` (group refresh) | `Codec.GroupRefresh` decides children and member resend; `["53", [lobby, Codec.GroupRefreshFlags(), parent, [children]]]`; with `Members` and resend, a member event for every announced peer of that lobby |
| 5 | 106, `FriendJoining`, one string of 1-32 bytes | `["106", [target, locations...]]`; locations come from `Codec.FriendLocation(member)` only when `Friends.IsFriend(user, target)` and the target is a lobby member |
| 6 | 23 parent join | requires the lobby-server login (else close); `Codec.JoinParentLobby(values)`; `["38", ["23", [result]]]`, then `["53", [lobby, "256", parent, [children]]]`. With `Members`: joins the member list (moving to another parent lobby first leaves the current room, publishing `GuestLeft` reason `moved`, unbinding a hosted room and recording the closed room, then departs the old lobby), sends every announced peer's member event, and with `SelfMemberEvent` the joiner's own event last |
| 7 | 42 after a parent join, not in a room (parent player data) | `Codec.ParentPlayerInfo(values)`; relay `Confirm` when a relay is attached; `["38", ["42"]]`; with `Members`: stores the data and announces the member (`LobbyMemberEvent` the first time, `LobbyPlayerUpdate` after), publishing `MemberChanged` |
| 8 | 12, `LobbyCreate` (create a room) | requires lobby login, a parent join and no hosted room (else close); multi-lobby titles must name their own lobby; `Register`, relay `Room` (before activation), activate, bind the creator as host; `["38", ["12", [Codec.LobbyCreateResult()]]]`. With `Members`: pushes the room listing `["53", [lobby, "256", parent, [[group]]]]` to the lobby's peers (and the creator with `CreatorRoomListing`) and moves the creator into the room |
| 9 | 30, `Members` and a match service attached, `values[0]` a match ID (string) | handed to [match](match.md) `Results` |
| 10 | 15, 17, 30, 31, 33 from a connection hosting a room, `LobbyCreate` | room update: `Codec.RoomUpdate`, relay `Room`, `["38", [subtype, [reply]]]`; with `Members` a non-nil `Codec.RoomUpdateEvent` goes to the room's lobby; 17 then calls match `RoundStarted` |
| 11 | a subtype in `RoomNoticeSubtypes`, `LobbyCreate` (one-way room report) | in an active joined room: `Codec.RoomNotice`; a non-nil `Codec.RoomNoticeReply` is sent and then match `NoticeCompleted` runs; a report naming the connection's last closed room is ignored, even after joining another room, unless that room is the current one; otherwise close |
| 12 | 24 with 5 strings (join a room) | see *Joining* below |
| 13 | 46 with one room number (additional room info) | `["38", ["46", [id, bin AdditionalInfo]]]`, or no reply when the room is not active |
| 14 | 34 or 70, `IgnoreLateGameReports`, lobby-logged-in, naming the last closed room (and not the current one) | ignored without a reply; the sign-in stays |
| 15 | 34 in a joined room (game connected) | the room must still be active (a racing worker expiry is ignored with `IgnoreLateGameReports`, else close); `Codec.GameConnected`; no reply |
| 16 | 70 in a joined room (game transition) | `Codec.GameTransition`; no reply |
| 17 | 42 in a joined room, one binary of at most 16,384 bytes (room player data) | see *Room player data* below |
| 18 | 8 with one string (leave) | see *Leaving* below |
| 19 | 10 with three strings (kick) `[room, player, text]` | the owner of that room removes a player: the player leaves as on its own 8 (membership, host-channel and relay updates, `GuestLeft` reason `kicked`; with `Members` it returns to the parent lobby and, with `SelfRoomMemberEvent`, gets its own 51) and gets no reply of its own; the owner gets `["38", ["10", [room, player]]]`, also when the player is already gone. Anyone else, another room or the owner itself gets `["39", ["10", ["1", room, player]]]`. 187 sends it when a guest drops out of the session (`0x0041ecd0`; reply reader `0x00376330`) |
| - | anything else | not taken: the connection closes |

Rows 10 and 11 come before 15 and 16, so a title that lists 34 or 70 in
`RoomNoticeSubtypes` (R6, 187) treats them as room reports.

**Joining (24).** `values` are `[room, password, decimal, decimal, string]` (the last is not parsed). The
room must be active and of this product, else close. A wrong password asks
`Codec.RoomJoinFailure(room, "password")`: nil closes, otherwise
`["39", ["24", [failure]]]`. A full room asks for `"full"` the same way. On
success the previous room is left (for a different room, the host channel gets `MemberLeft` when its host had been told about the guest; rejoining the same room sends none), the member added (the owner rebinds as
host), `["38", ["24", [Codec.RoomJoinResult()]]]` is sent, then the room
record `["53", [id, "64", [group]]]`. With `Members` the member moves into the
room; `SelfRoomMemberEvent` sends the joiner's own event before the room
record; unless `NoRoomJoinMemberResend`, the announced members already in the
room are sent.

**Room player data (42 in a room).** `Codec.RoomPlayerInfo` normalizes it; the
room must still be active (else close). With a relay attached, relay `Confirm`
(for every player of a title without `Members`, for members otherwise). With
`Members`: a `LobbyPlayerUpdate` to the lobby when the data changed. Without
`Members`, a guest's data (as the relay confirmed it, else raw) goes to the
host channel's `MemberInfo` (not for the owner or a dedicated room). Reply `["38", ["42"]]`, then once per join
`Codec.GameStartedFields(room)` (GAME_STARTED, 56) unless `NoGameStarted`, or
the sender is the owner and `NoOwnerGameStarted`.

**Leaving (8).** Only `"0"`, the own lobby, the joined room, the last closed
room or the hosted room are accepted; another group is ignored without a reply.
Reply `["38", ["8", [group]]]`. `"0"` or the lobby leaves the parent (member
departure); a room returns the member to its lobby. A hosted room is unbound,
and removed with its last host connection.

**Pushes.** Room removal sends `["55", [id]]` to each connection that had
joined it (it stays signed in) and, with `Members`, to parent members of the
same product who do not own it. Member events, departures and listings are
`d1` pushes rewritten per viewer by the relay when one is attached.

**Relay hooks.** With a relay attached: parent and room player data pass
through `Confirm(peer, info)`; a lobby-created room through `Room` before
activation and after each update; a launcher-registered room through `Room`
on activation (a failure refuses the activation, `room activation refused`:
the room stays pending and unlisted and `Activate` returns nil; re-activating
an active room only logs `room not relayed`);
room moves call `MembershipChanged(peer.Key)` (from the member's group change
with `Members`, else on join, leave and room removal). `RelayPeers` lists the
players a relay may lease to (`lobby.Peer{Key, Name, Address, Room}`): parent
members with `Members`, else one peer per address and account (`Key` is the
`Member`) for its lobby-server and launcher sessions and its pending or
active rooms.
`Room.HostAddress()`/`HostLocalAddress()` give the address guests dial (the
relay's when `Room.Relayed()`); codecs use them instead of `PeerIP`.

### Rooms

`Register` validates a registration through `Codec.Registration` and stores a
pending room (120 s); a repeat with identical settings keeps its ID. IDs start
at 1000 and are negated with `NegativeRoomIDs`. A room becomes active on its
host's `d2`, host-channel login or (lobby-created) at creation, and is removed
when its last host connection unbinds; removal publishes `RoomRemoved`.
`GroupFields` is the common 20-field group record with
`Codec.GroupFlags(room.Flags)`. With `Options.Dedicated`, a dedicated room
(owner `tubisoft-worker`, never signable) mirrors the provider's advertisement;
lookups re-sync it, and `internal/server` runs `PollDedicated(ctx, 1s)`, as the Python service's worker watcher did, so a
stopped server's room disappears (and its members are told) even when no
client asks.

## Configuration

`lobby.Options` (names starting with `No` negate a Python default):

| Field | Effect |
| --- | --- |
| `Codec` | required; the title's record layouts |
| `Discovery` | serves the parent-lobby directory |
| `Rooms` | hosting and joining (implies discovery) |
| `LobbyCreate` | rooms are created by operation 12, and room updates (15/17/30/31/33) and room notices are served |
| `Members` | parent-lobby member announcements on the lobby connection; enables presence and the match hand-off |
| `SelfMemberEvent` | a parent join also announces the joiner to itself |
| `SelfRoomMemberEvent` | self join/leave events for the client's own room (187) |
| `NoRoomJoinMemberResend` | a room join does not re-send the room's members |
| `CreatorRoomListing` | the creator also receives the new room's listing |
| `NegativeRoomIDs` | rooms use non-positive IDs |
| `FriendJoining` | answers operation 106 |
| `ProductRoomCatalog` | answers operation 109 |
| `NoGameStarted` | joining guests get no GAME_STARTED |
| `NoOwnerGameStarted` | the owner gets no GAME_STARTED after its own data |
| `RoomNoticeSubtypes` | one-way in-room reports handled by `Codec.RoomNotice` |
| `Dedicated func() *Dedicated` | polled for a dedicated server room |
| `IgnoreLateGameReports` | a 34/70 that raced its room's removal is ignored instead of closing (GR2) |

No environment settings of its own; titles read theirs (GR2's
`TUBISOFT_GR2_WORKER_STATE`) through `title.Env.Getenv`.

## Title codec

`lobby.Codec` is three interfaces. Embed `lobby.Base` and call `Bind(self)` so
the defaults that call other hooks (`LobbyRecord`, `LobbyPlayerUpdate`) reach
the title's overrides. `Base` fields: `Slug` (for errors),
`BigEndianAddresses` (player-data addresses for `PlayerEndpoint`, matching the
NAT order), `NoRefreshMemberResend`.

| Hook | Used for | `Base` default |
| --- | --- | --- |
| **Directory** | | |
| `DiscoveryLogin(fields)` | validates operation 21 | accept |
| `JoinParentLobby(fields)` | validates 23, returns the success list | unsupported |
| `ParentPlayerInfo(fields)` | parent player data (42) | unsupported |
| `LobbyIDs()` | the title's parent lobbies | `["1"]` |
| `ParentLobby(players)` | the parent folder record | unsupported |
| `LobbyRecord(lobby, players)` | a parent record with `Members` | `ParentLobby(players)` |
| `GroupRefresh(values)` | refresh (9): with children? resend members? | children, resend unless `NoRefreshMemberResend` |
| `GroupRefreshFlags(values)` | flags field of the refresh reply | `"256"` |
| `RoomCatalog(fields)` | validates 109 | unsupported |
| `LauncherGroups()` | `d9` group records | unsupported |
| **Rooms** | | |
| `Registration(fields, peerIP)` | `d5` or operation 12 into a `RoomSpec` | unsupported |
| `GroupFlags(flags)` | advertised group flags | unsupported |
| `RoomJoinResult(room)` | 24 success list | `[room ID]` |
| `RoomJoinFailure(room, reason)` | 24 failure list (`password`, `full`) | nil (close) |
| `LobbyCreateResult(room)` | 12 success list | unsupported |
| `RoomUpdate(room, subtype, values)` | applies 15/17/30/31/33, returns the reply list | unsupported |
| `RoomUpdateEvent(room, subtype)` | push to members after an update | nil (none) |
| `RoomNotice(room, subtype, values)` | validates a room report | unsupported |
| `RoomNoticeReply(room, subtype)` | completion reply, or nil | nil |
| `RoomPlayerInfo(fields)` | room player data (42) | one binary of at most 16,384 bytes |
| `GameStartedFields(room)` | GAME_STARTED (56) | unsupported |
| `GameConnected`, `GameTransition` | validate 34 and 70 | unsupported |
| `HostEndpoint(room, peerIP)`, `PlayerEndpoint(info, peerIP)` | log descriptions of the endpoint (`EndpointShape` includes the address and port with its classification) | `"unknown"`; `EndpointShape` |
| **Members** | | |
| `LobbyMemberEvent(member)` | member joined/moved | unsupported |
| `LobbyPlayerUpdate(member)` | member data changed | `LobbyMemberEvent` |
| `LobbyMemberLeft(member)` | member left a room or the lobby | unsupported |
| `FriendLocation(member)` | 106 locations | unsupported |

An "unsupported" result is a `game.ErrUnsupported` error: the request closes
the connection, as `UnsupportedOperation` did in Python.

## Collaborators

| Direction | What |
| --- | --- |
| needs | router `*Handoffs` (required at construction) |
| attaches (optional) | `Match` (`Results`, `RoundStarted`, `NoticeCompleted`), `HostChannel` (`MemberInfo`, `MemberLeft`), `Relay` (`MemberEvent`, `MembershipChanged(key)`, `Confirm(peer, info)`, `Room`), `Friends` (`IsFriend`) |
| provides | `HostRoom`, `JoinedRoom`, `Member`, `LobbyMembers`, `RelayPeers`, `SignedIn(address, account)` (any signed-in connection of the title, for a relay's sign-in NAT proof), `RelayedRoom(room)` (with `Members`: lists a room the relay advertised again, after a direct failure or a replaced lease, to the parent members outside it and re-sends its owner's member event), `InRoom`, `ActiveRoom`, `Activate`, `Remove`, `ExpirePending`, `BindHost`/`UnbindHost`, `Children`, `GroupFields`, `SyncDedicated`, `PollDedicated` |
| publishes | `lobby.RoomRemoved` (`*Room`, after it leaves the registry), `lobby.MemberChanged` (`MemberChange{Member, Left, Session}` on announce, move, update, departure), and for an adaptive relay `lobby.GuestJoined`, `lobby.GameConnected`, `lobby.GuestLeft` (`RoomGuest{Room, Member, Name, Reason}`: a non-owner joins a hosted room; an operation 34 is accepted, as a game report or a room notice; a guest leaves, moves, disconnects or loses its room) |
| subscribes | none |
| per-session state | lobby login, parent join and data, hosted and joined room, GAME_STARTED and host-notified flags, last closed room (`service.State` key `lobby`); service-wide rooms, members in join order and open sessions |
| open hook | records the session (each open session is told about removed rooms) |
| close hook | forgets the session; with `Members` departs the parent lobby; leaves the joined room (and tells the host channel); unbinds the hosted room, removing it with its last host connection |

## Titles using it

| Title | Options | Codec notes | Evidence |
| --- | --- | --- | --- |
| `xiii` | `Rooms` | launcher registration (`d5`/`d9`), group flag 0x08, GAME_STARTED with both addresses | [launcher and registration](../games/xiii/network-protocol.md#launcher-and-registration) |
| `gr2` | `Discovery`; with `TUBISOFT_GR2_WORKER_STATE`: `Rooms`, `Dedicated` (worker file), `IgnoreLateGameReports` | room hooks refuse without a worker | [parent lobby](../games/gr2/network.md#entering-the-parent-lobby-23), [worker join](../games/gr2/workers.md#join-and-lifetime) |
| `r6` | `Discovery`, `Rooms`, `LobbyCreate`, `Members`, `NegativeRoomIDs`, `NoGameStarted`, `NoOwnerGameStarted`, notices 34/35/44/45/70 | | [creating a game](../games/r6/network.md#creating-a-game-lobby-operation-12), [listing](../games/r6/network.md#listing-a-hosted-game), [joining](../games/r6/network.md#player-counts-and-joining) |
| `rod` | as R6 plus `SelfMemberEvent`, `SelfRoomMemberEvent`, `ProductRoomCatalog`, `NoRoomJoinMemberResend`, `CreatorRoomListing` | `Base{BigEndianAddresses, NoRefreshMemberResend}` | [discovery](../games/rod/network.md#discovery-and-room-records), [creation and joins](../games/rod/network.md#creation-joins-and-peer-membership) |
| `bia` | `Discovery`, `Rooms`, `LobbyCreate`, `Members`, `NegativeRoomIDs`, `FriendJoining`, `CreatorRoomListing`, `SelfMemberEvent`, `NoGameStarted`, `NoOwnerGameStarted`, notices 34/35/44/45/70 | `Base{BigEndianAddresses}`; protected rooms (`RoomJoinFailure`) | [lobby operations](../games/bia/network.md#lobby-operations), [joining a friend](../games/bia/network.md#joining-a-friend-retail-run-9-then-static) |
| `eib` | as BiA | BiA's codec with two parent lobbies (`LobbyIDs` `1`, `2`), its own `GroupRefreshFlags` and `LobbyRecord` | [lobby type](../games/eib/network.md#lobby-type) |

## Tests

`lobby`: black-box suites in `tests/service/lobby`.

```sh
scripts/go test ./tests/service/lobby/...
```
