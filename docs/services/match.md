# Match

Package `internal/service/match`. Index: [services](README.md).

## Role

In the original Game Service the [lobby](lobby.md) server also carried a
room's match lifecycle: the host announced a round start, posted results, and
the results fed the Proxy's ladders. Tubisoft splits that bookkeeping out of
the lobby into the match service: match IDs, each match's recorded mode
(operation-17 state), the eligible players (accounts in the room since the
match started) and unrecorded results. Titles supply the events pushed to the
room and, optionally, a stored ladder.

## Messages it owns

The match service registers no message handlers; the lobby calls it, so it
only exists on titles with a lobby (`title.Assemble` refuses `Match` without
`Lobby`). The lobby calls `Results` and `RoundStarted` only with its `Members`
option; `NoticeCompleted` runs after any completed room notice (which needs
`LobbyCreate`). Events always go to the parent-lobby members whose group is
the room, so without `Members` nobody receives them.

| Entry point | Called when | Behavior | Reply / push |
| --- | --- | --- | --- |
| `Results` | `d1` 30 whose first value is the match ID (lobby dispatch row 9) | Only the room's owner reports (others: ignored, no reply). A match ID other than the room's current match is acknowledged and ignored. Entries (`values[2:]`) for players not in the room since the match started are dropped. `Codec.MatchResultsEvent(..., nil)` validates them first: a codec error is acknowledged and the results are not kept (an earlier kept result stays). With a ladder, `Ladder.Provisional` (lock released) then checks them; its error is a storage failure that drops the kept result and closes the owner. Otherwise, with a ladder, the result is kept as the match's unrecorded result. | ack `["38", ["30", [match ID]]]`; then `Codec.MatchResultsEvent(matchID, entries, mode, changes)` to every member in the room when non-nil |
| `RoundStarted` | after an accepted room update 17 from the owner | drops the room's unfinished match, allocates the next match ID (from 1), remembers `values[1]` as its mode when present, records the room's members as eligible | `Codec.MatchStartedEvent(room, matchID)` to every member in the room; an error closes the owner |
| `NoticeCompleted` | after a room notice whose `RoomNoticeReply` was sent | only for subtype 45, from the room's owner, with a ladder: the match is forgotten first, then `Ladder.Record` (lock released) stores the kept result with its mode, so a storage error loses that result | `MatchResultsEvent(..., changes)` to every member in the room; an error closes the owner |

`Results` closes the owner's connection only on a `Provisional` storage failure;
errors from the other two close it too, as the Python hooks raised. Bounds: at most 1,024
remembered modes and 256 unrecorded results (oldest dropped first).

## Configuration

`match.Options`:

| Field | Effect |
| --- | --- |
| `Codec` | the title's match events (required) |
| `Ladder` | optional stored ladder; without one, results are relayed to the room but never kept or recorded, and 45 records nothing |

No environment settings.

## Title codec

`match.Codec` (no `Base`):

| Hook | Used for |
| --- | --- |
| `MatchStartedEvent(room, matchID)` | push when a round starts |
| `MatchResultsEvent(matchID, entries, mode, changes)` | validation (called first with nil `changes`), the push for accepted results (`changes` from `Provisional`, or nil without a ladder) and for the recorded finish (`changes` from `Record`); an error rejects the results, except for the finish event: `Record` has already stored the result, so an error stops the push and closes the owner's connection but keeps the result. A ladder's `Provisional` must check no more strictly than its codec |

`match.Ladder` (`game.Ladder` satisfies it): `Provisional(ctx, entries, mode)`
validates a mid-round report and returns rating changes without storing;
`Record(ctx, entries, mode)` stores the finished match. A mode of the zero
`gs.Value` means no recorded mode. This is a title's own ladder, not the
[shared ladder](ladder.md).

## Collaborators

| Direction | What |
| --- | --- |
| needs (`match.Lobby`) | `HostRoom(session)`, `InRoom(roomID)` |
| provides | implements `lobby.Match`; `RoomMatch`, `Mode`, `PendingResult`, `Forget` (tests and titles) |
| subscribes | `lobby.RoomRemoved`: forgets the room's match, mode, eligible players and unrecorded result |
| publishes | none |
| per-session state | none; service-wide maps keyed by room and match ID |
| close hook | none (room removal covers it) |

## Titles using it

| Title | Options | Evidence |
| --- | --- | --- |
| `r6` | R6 match codec and R6's stored Elo ladder | [match start and results](../games/r6/network.md#match-start-and-results), [ladders](../games/r6/network.md#ladders-and-the-tubisoft-elo-rating) |
| `rod` | `MatchStartedEvent` is `["62", [room ID, match ID]]`; `MatchResultsEvent` is unsupported, so results are acknowledged and dropped; no ladder | [room updates and match transitions](../games/rod/network.md#room-updates-and-match-transitions) |
| `bia`, `eib` | BiA's match codec (EiB overrides `MatchResultsEvent` with its operation 71) and the title's stored versus ladder (none only when the store is nil) | [BiA results](../games/bia/network.md#results-retail-run-8), [EiB match results](../games/eib/network.md#match-results) |
| `xiii`, `gr2` | not composed (GR2 match results come from workers through the [results API](ladder.md)) | [GR2 match results](../games/gr2/workers.md#match-results) |

## Tests

`match`: black-box suites in `tests/service/match` and in-package unit tests of internals in `internal/service/match`.

```sh
scripts/go test ./tests/service/match/... ./internal/service/match/...
```
