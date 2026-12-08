// Package ladder is the shared, account-backed match-result ladder,
// independent of game wire formats (the Python service's ladder.py).
//
// Only authenticated workers record results (internal/service/results). Native
// rating or skill formulas are not invented here: boards expose raw totals,
// scoped by product and optional mode. Persistence is storage.ResultLadder.
package ladder

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// Schema is the only accepted result document schema.
const Schema = "tubisoft-match-result-v1"

// Counters are the per-participant statistics, in storage column order.
var Counters = [...]string{"kills", "deaths", "team_kills", "suicides", "shots", "hits", "play_ms", "rounds_won"}

const (
	// MaxNumber bounds every statistic and round number.
	MaxNumber   = 0x7fffffff
	maxPlayers  = 16
	maxAccount  = 128
	maxOffset   = 100000
	maxLimit    = 100
	DefaultSize = 100
)

var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,96}$`)

var (
	// ErrInvalid is wrapped by every validation error (LadderError).
	ErrInvalid = errors.New("invalid ladder result")
	// ErrConflictingReport: the result identity already has different
	// content. Nothing changed.
	ErrConflictingReport = storage.ErrLadderConflict
	// ErrUnknownAccount: a participant account does not exist. Nothing
	// was stored; the same report may be retried after the account exists.
	ErrUnknownAccount = storage.ErrLadderUnknownAccount
)

func invalid(reason string) error { return fmt.Errorf("%w: %s", ErrInvalid, reason) }

// Number checks a bounded nonnegative statistic.
func Number(value, high int64) (int64, error) {
	if value < 0 || value > high {
		return 0, invalid("bounded nonnegative statistic required")
	}
	return value, nil
}

// Token checks a result identity (product, mode, worker or match).
func Token(value string) error {
	if !tokenPattern.MatchString(value) {
		return invalid("invalid result identity")
	}
	return nil
}

// Stats are one participant's counters.
type Stats = storage.LadderCounters

// Player is one participant.
type Player struct {
	Slot int
	// Account is the account name; "" for a guest (null). Normalization
	// case-folds it.
	Account string
	Team    int
	Stats   Stats
}

// Report is a match-result document (one round).
type Report struct {
	Schema, Product, Mode, Worker, Match string
	Round                                int64
	// Winner is 2 (Alpha) or 3 (Bravo); 0 for a draw (null).
	Winner  int
	Ranked  bool
	Players []Player
	// folded: Normalized produced this report, so its accounts are already
	// case-folded and their input spelling was length-checked.
	folded bool
}

// Receipt reports what Record did: whether the round was newly stored, and
// whether it is credited to the account ladder (ranked).
type Receipt struct{ Inserted, Credited bool }

func counterValues(s Stats) [8]int64 {
	return [8]int64{s.Kills, s.Deaths, s.TeamKills, s.Suicides, s.Shots, s.Hits, s.PlayMS, s.RoundsWon}
}

// validAccount checks an account spelling of at most limit characters.
func validAccount(account string, limit int) bool {
	if !utf8.ValidString(account) {
		return false
	}
	n := utf8.RuneCountInString(account)
	if n < 1 || n > limit {
		return false
	}
	for _, c := range account {
		if c < 32 || c == 127 {
			return false
		}
	}
	return true
}

// Normalized validates a typed report and returns its canonical form:
// accounts case-folded and players in slot order (normalize in Python).
func (r Report) Normalized() (Report, error) {
	if r.Schema != Schema {
		return Report{}, invalid("exact result schema required")
	}
	for _, id := range []string{r.Product, r.Mode, r.Worker, r.Match} {
		if err := Token(id); err != nil {
			return Report{}, err
		}
	}
	if _, err := Number(r.Round, MaxNumber); err != nil {
		return Report{}, err
	}
	if r.Round == 0 {
		return Report{}, invalid("positive round required")
	}
	if r.Winner != 0 && r.Winner != 2 && r.Winner != 3 {
		return Report{}, invalid("winner must be Alpha, Bravo or draw")
	}
	if len(r.Players) < 1 || len(r.Players) > maxPlayers {
		return Report{}, invalid("bounded participant list required")
	}
	out := r
	out.Players = make([]Player, 0, len(r.Players))
	slots := map[int]bool{}
	accounts := map[string]bool{}
	teams := map[int]bool{}
	guest := false
	for _, p := range r.Players {
		if _, err := Number(int64(p.Slot), 15); err != nil {
			return Report{}, err
		}
		if slots[p.Slot] {
			return Report{}, invalid("duplicate participant slot")
		}
		slots[p.Slot] = true
		if p.Account != "" {
			// Folding expands a character to at most three.
			limit := maxAccount
			if r.folded {
				limit = 3 * maxAccount
			}
			if !validAccount(p.Account, limit) {
				return Report{}, invalid("invalid account identity")
			}
			p.Account = storage.Fold(p.Account)
			if accounts[p.Account] {
				return Report{}, invalid("duplicate account participant")
			}
			accounts[p.Account] = true
		} else {
			guest = true
		}
		if p.Team != 2 && p.Team != 3 {
			return Report{}, invalid("combat participant team required")
		}
		teams[p.Team] = true
		for _, v := range counterValues(p.Stats) {
			if _, err := Number(v, MaxNumber); err != nil {
				return Report{}, err
			}
		}
		out.Players = append(out.Players, p)
	}
	if r.Ranked && (guest || len(teams) != 2) {
		return Report{}, invalid("ranked rounds require verified accounts on both sides")
	}
	sortPlayers(out.Players)
	out.folded = true
	return out, nil
}

func sortPlayers(players []Player) {
	for i := 1; i < len(players); i++ {
		for j := i; j > 0 && players[j].Slot < players[j-1].Slot; j-- {
			players[j], players[j-1] = players[j-1], players[j]
		}
	}
}

// Canonical returns the normalized report's canonical JSON, byte for byte the
// Python service's json.dumps(value, sort_keys=True, separators=(',',':'),
// ensure_ascii=True), whose SHA-256 is the stored digest. Call it on a
// Normalized report.
func (r Report) Canonical() []byte {
	var b strings.Builder
	b.WriteString(`{"match":`)
	writeString(&b, r.Match)
	b.WriteString(`,"mode":`)
	writeString(&b, r.Mode)
	b.WriteString(`,"players":[`)
	for i, p := range r.Players {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"account":`)
		if p.Account == "" {
			b.WriteString("null")
		} else {
			writeString(&b, p.Account)
		}
		b.WriteString(`,"slot":` + strconv.Itoa(p.Slot) + `,"stats":{`)
		// Sorted counter names.
		s := p.Stats
		for j, kv := range []struct {
			k string
			v int64
		}{{"deaths", s.Deaths}, {"hits", s.Hits}, {"kills", s.Kills}, {"play_ms", s.PlayMS},
			{"rounds_won", s.RoundsWon}, {"shots", s.Shots}, {"suicides", s.Suicides}, {"team_kills", s.TeamKills}} {
			if j > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`"` + kv.k + `":` + strconv.FormatInt(kv.v, 10))
		}
		b.WriteString(`},"team":` + strconv.Itoa(p.Team) + `}`)
	}
	b.WriteString(`],"product":`)
	writeString(&b, r.Product)
	b.WriteString(`,"ranked":` + strconv.FormatBool(r.Ranked))
	b.WriteString(`,"round":` + strconv.FormatInt(r.Round, 10))
	b.WriteString(`,"schema":`)
	writeString(&b, r.Schema)
	b.WriteString(`,"winner":`)
	if r.Winner == 0 {
		b.WriteString("null")
	} else {
		b.WriteString(strconv.Itoa(r.Winner))
	}
	b.WriteString(`,"worker":`)
	writeString(&b, r.Worker)
	b.WriteByte('}')
	return []byte(b.String())
}

// writeString is Python's ensure_ascii string encoder.
func writeString(b *strings.Builder, s string) {
	const hexDigits = "0123456789abcdef"
	u := func(c rune) {
		b.WriteString(`\u`)
		for shift := 12; shift >= 0; shift -= 4 {
			b.WriteByte(hexDigits[(c>>shift)&0xf])
		}
	}
	b.WriteByte('"')
	for _, c := range s {
		switch {
		case c == '"':
			b.WriteString(`\"`)
		case c == '\\':
			b.WriteString(`\\`)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\r':
			b.WriteString(`\r`)
		case c == '\t':
			b.WriteString(`\t`)
		case c == '\b':
			b.WriteString(`\b`)
		case c == '\f':
			b.WriteString(`\f`)
		case c >= ' ' && c <= '~':
			b.WriteRune(c)
		case c > 0xffff:
			c -= 0x10000
			u(0xd800 | (c>>10)&0x3ff)
			u(0xdc00 | c&0x3ff)
		default:
			u(c)
		}
	}
	b.WriteByte('"')
}

// Ladder records results and reads boards.
type Ladder struct{ store storage.ResultLadder }

func New(store storage.ResultLadder) *Ladder { return &Ladder{store: store} }

// Record validates and stores one round idempotently. A retry with the same
// normalized content returns Inserted false; different content under the
// same identity returns ErrConflictingReport; an unknown account returns
// ErrUnknownAccount and stores nothing.
func (l *Ladder) Record(ctx context.Context, report Report) (Receipt, error) {
	value, err := report.Normalized()
	if err != nil {
		return Receipt{}, err
	}
	raw := value.Canonical()
	sum := sha256.Sum256(raw)
	round := storage.LadderRound{
		Worker: value.Worker, Match: value.Match, Round: int(value.Round), Product: value.Product, Mode: value.Mode,
		Digest: hex.EncodeToString(sum[:]), Payload: string(raw), Ranked: value.Ranked, Winner: value.Winner,
	}
	for _, p := range value.Players {
		round.Results = append(round.Results, storage.LadderResult{Slot: p.Slot, Account: p.Account, Team: p.Team, LadderCounters: p.Stats})
	}
	inserted, ranked, err := l.store.RecordLadderRound(ctx, round)
	if err != nil {
		return Receipt{}, err
	}
	return Receipt{Inserted: inserted, Credited: ranked}, nil
}

// Totals is one account's row on a board.
type Totals = storage.LadderTotals

func checkScope(product, mode string) error {
	if err := Token(product); err != nil {
		return err
	}
	if mode != "" {
		return Token(mode)
	}
	return nil
}

// Leaderboard returns a product's ranked board, of one mode unless mode is
// "". Python's defaults are limit 100 and offset 0.
func (l *Ladder) Leaderboard(ctx context.Context, product, mode string, limit, offset int) ([]Totals, error) {
	if err := checkScope(product, mode); err != nil {
		return nil, err
	}
	if _, err := Number(int64(offset), maxOffset); err != nil {
		return nil, err
	}
	if _, err := Number(int64(limit), maxLimit); err != nil {
		return nil, err
	}
	if limit == 0 {
		return nil, invalid("positive board limit required")
	}
	return l.store.LadderBoard(ctx, product, mode, limit, offset)
}

// AccountStatistics returns an account's row of the full board, or nil.
func (l *Ladder) AccountStatistics(ctx context.Context, account, product, mode string) (*Totals, error) {
	if err := Token(product); err != nil {
		return nil, err
	}
	if account == "" {
		return nil, invalid("account identity required")
	}
	if mode != "" {
		if err := Token(mode); err != nil {
			return nil, err
		}
	}
	t, ok, err := l.store.LadderAccount(ctx, storage.Fold(account), product, mode)
	if err != nil || !ok {
		return nil, err
	}
	return &t, nil
}
