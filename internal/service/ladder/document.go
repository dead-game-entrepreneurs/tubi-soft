package ladder

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Decode parses a JSON result document strictly, as the Python results API's
// decode_document did: valid UTF-8, exactly one value, no duplicate object
// fields at any depth, and no non-finite numbers. Objects decode to
// map[string]any, arrays to []any and numbers to json.Number.
func Decode(raw []byte) (any, error) {
	if !utf8.Valid(raw) {
		return nil, invalid("result document is not UTF-8")
	}
	// Go would decode these as U+FFFD; Python's store refused them (400).
	if unpairedSurrogate(raw) {
		return nil, invalid("unpaired surrogate escape in result document")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	value, err := decodeValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, invalid("trailing data after result document")
	}
	return value, nil
}

// unpairedSurrogate reports a \uD800-\uDFFF escape inside a JSON string that
// is not a high surrogate escape followed by a low one.
func unpairedSurrogate(raw []byte) bool {
	inString := false
	for i := 0; i < len(raw); i++ {
		switch c := raw[i]; {
		case !inString:
			inString = c == '"'
		case c == '"':
			inString = false
		case c == '\\':
			unit, ok := escapeUnit(raw[i:])
			if !ok {
				i++ // a one-character escape
				continue
			}
			if unit >= 0xd800 && unit <= 0xdfff {
				low, ok := escapeUnit(raw[i+6:])
				if unit >= 0xdc00 || !ok || low < 0xdc00 || low > 0xdfff {
					return true
				}
				i += 6
			}
			i += 5
		}
	}
	return false
}

// escapeUnit parses a leading \uXXXX escape.
func escapeUnit(b []byte) (uint16, bool) {
	if len(b) < 6 || b[0] != '\\' || b[1] != 'u' {
		return 0, false
	}
	n, err := strconv.ParseUint(string(b[2:6]), 16, 16)
	return uint16(n), err == nil
}

func decodeValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, invalid("malformed result JSON")
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			object := map[string]any{}
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return nil, invalid("malformed result JSON")
				}
				key, ok := keyTok.(string)
				if !ok {
					return nil, invalid("malformed result JSON")
				}
				if _, dup := object[key]; dup {
					return nil, invalid("duplicate result field")
				}
				if object[key], err = decodeValue(dec); err != nil {
					return nil, err
				}
			}
			if _, err := dec.Token(); err != nil {
				return nil, invalid("malformed result JSON")
			}
			return object, nil
		case '[':
			list := []any{}
			for dec.More() {
				item, err := decodeValue(dec)
				if err != nil {
					return nil, err
				}
				list = append(list, item)
			}
			if _, err := dec.Token(); err != nil {
				return nil, invalid("malformed result JSON")
			}
			return list, nil
		}
		return nil, invalid("malformed result JSON")
	default:
		return tok, nil
	}
}

// integer is Python's type(value) is int for a decoded JSON value: a number
// written without fraction or exponent. Values beyond int64 report out of
// range, which every caller rejects.
func integer(value any) (n int64, isInt, inRange bool) {
	num, ok := value.(json.Number)
	if !ok || strings.ContainsAny(string(num), ".eE") {
		return 0, false, false
	}
	n, err := strconv.ParseInt(string(num), 10, 64)
	return n, true, err == nil
}

func boundedNumber(value any, high int64) (int64, error) {
	n, isInt, inRange := integer(value)
	if !isInt || !inRange || n < 0 || n > high {
		return 0, invalid("bounded nonnegative statistic required")
	}
	return n, nil
}

func exactFields(object map[string]any, names ...string) bool {
	if len(object) != len(names) {
		return false
	}
	for _, name := range names {
		if _, ok := object[name]; !ok {
			return false
		}
	}
	return true
}

func tokenField(value any) (string, error) {
	s, ok := value.(string)
	if !ok {
		return "", invalid("invalid result identity")
	}
	return s, Token(s)
}

// Normalize validates a decoded result document (see Decode) with Python's
// exact schema and type rules and returns its canonical report.
func Normalize(document any) (Report, error) {
	doc, ok := document.(map[string]any)
	if !ok || !exactFields(doc, "schema", "product", "mode", "worker", "match", "round", "winner", "ranked", "players") ||
		doc["schema"] != Schema {
		return Report{}, invalid("exact result schema required")
	}
	r := Report{Schema: Schema}
	var err error
	for _, f := range []struct {
		name string
		dst  *string
	}{{"product", &r.Product}, {"mode", &r.Mode}, {"worker", &r.Worker}, {"match", &r.Match}} {
		if *f.dst, err = tokenField(doc[f.name]); err != nil {
			return Report{}, err
		}
	}
	if r.Round, err = boundedNumber(doc["round"], MaxNumber); err != nil {
		return Report{}, err
	}
	if doc["winner"] != nil {
		w, isInt, inRange := integer(doc["winner"])
		if !isInt || !inRange || w != 2 && w != 3 {
			return Report{}, invalid("winner must be Alpha, Bravo or draw")
		}
		r.Winner = int(w)
	}
	if r.Ranked, ok = doc["ranked"].(bool); !ok {
		return Report{}, invalid("explicit ranked decision required")
	}
	rows, ok := doc["players"].([]any)
	if !ok || len(rows) < 1 || len(rows) > maxPlayers {
		return Report{}, invalid("bounded participant list required")
	}
	for _, item := range rows {
		row, ok := item.(map[string]any)
		if !ok || !exactFields(row, "slot", "account", "team", "stats") {
			return Report{}, invalid("exact participant schema required")
		}
		var p Player
		slot, err := boundedNumber(row["slot"], 15)
		if err != nil {
			return Report{}, err
		}
		p.Slot = int(slot)
		if row["account"] != nil {
			account, ok := row["account"].(string)
			if !ok || !validAccount(account, maxAccount) {
				return Report{}, invalid("invalid account identity")
			}
			p.Account = account
		}
		team, isInt, inRange := integer(row["team"])
		if !isInt || !inRange || team != 2 && team != 3 {
			return Report{}, invalid("combat participant team required")
		}
		p.Team = int(team)
		stats, ok := row["stats"].(map[string]any)
		if !ok || !exactFields(stats, Counters[:]...) {
			return Report{}, invalid("exact counter schema required")
		}
		for _, f := range []struct {
			name string
			dst  *int64
		}{{"kills", &p.Stats.Kills}, {"deaths", &p.Stats.Deaths}, {"team_kills", &p.Stats.TeamKills},
			{"suicides", &p.Stats.Suicides}, {"shots", &p.Stats.Shots}, {"hits", &p.Stats.Hits},
			{"play_ms", &p.Stats.PlayMS}, {"rounds_won", &p.Stats.RoundsWon}} {
			if *f.dst, err = boundedNumber(stats[f.name], MaxNumber); err != nil {
				return Report{}, err
			}
		}
		r.Players = append(r.Players, p)
	}
	return r.Normalized()
}

// Parse decodes and normalizes a JSON result document.
func Parse(raw []byte) (Report, error) {
	doc, err := Decode(raw)
	if err != nil {
		return Report{}, err
	}
	return Normalize(doc)
}

// IsInvalid reports a validation error (Python's LadderError other than
// ConflictingReport and UnknownAccount).
func IsInvalid(err error) bool { return errors.Is(err, ErrInvalid) }
