package gs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
)

// Bounds for the GS data-list subset. They are local resource limits;
// MaxItems fits a full 64-player R6 results report (about 1,670 items).
const (
	MaxPayload = 65535
	MaxDepth   = 16
	MaxItems   = 2048
)

type Kind uint8

const (
	String Kind = iota + 1
	Binary
	List
)

// Value is one GS data item. String text holds the raw wire bytes (no NUL);
// they are usually, but not necessarily, UTF-8. The outer list of a message has
// no delimiters on the wire.
type Value struct {
	Kind  Kind
	Text  string
	Bytes []byte
	Items []Value
}

func S(text string) Value           { return Value{Kind: String, Text: text} }
func B(data []byte) Value           { return Value{Kind: Binary, Bytes: data} }
func L(items ...Value) Value        { return Value{Kind: List, Items: items} }
func (v Value) IsString() bool      { return v.Kind == String }
func (v Value) IsBinary() bool      { return v.Kind == Binary }
func (v Value) IsList() bool        { return v.Kind == List }
func (v Value) Is(text string) bool { return v.Kind == String && v.Text == text }

func (v Value) Equal(other Value) bool {
	if v.Kind != other.Kind {
		return false
	}
	switch v.Kind {
	case String:
		return v.Text == other.Text
	case Binary:
		return bytes.Equal(v.Bytes, other.Bytes)
	case List:
		return EqualValues(v.Items, other.Items)
	}
	return true
}

func EqualValues(a, b []Value) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !a[i].Equal(b[i]) {
			return false
		}
	}
	return true
}

var (
	errTooDeep    = errors.New("gs: data nesting is too deep")
	errTooMany    = errors.New("gs: too many data items")
	errTooLarge   = errors.New("gs: data exceeds the local payload limit")
	errUnexpected = errors.New("gs: unexpected list terminator")
)

// Decode parses a GS data list.
func Decode(data []byte) ([]Value, error) {
	if len(data) > MaxPayload {
		return nil, errTooLarge
	}
	d := decoder{data: data}
	return d.parse(0, false)
}

type decoder struct {
	data   []byte
	offset int
	items  int
}

func (d *decoder) parse(depth int, nested bool) ([]Value, error) {
	if depth > MaxDepth {
		return nil, errTooDeep
	}
	values := []Value{}
	for d.offset < len(d.data) {
		tag := d.data[d.offset]
		d.offset++
		if tag == ']' {
			if !nested {
				return nil, errUnexpected
			}
			return values, nil
		}
		d.items++
		if d.items > MaxItems {
			return nil, errTooMany
		}
		switch tag {
		case 's':
			end := bytes.IndexByte(d.data[d.offset:], 0)
			if end < 0 {
				return nil, errors.New("gs: unterminated string")
			}
			values = append(values, S(string(d.data[d.offset:d.offset+end])))
			d.offset += end + 1
		case 'b':
			if d.offset+4 > len(d.data) {
				return nil, errors.New("gs: truncated binary length")
			}
			size := binary.BigEndian.Uint32(d.data[d.offset:])
			d.offset += 4
			if uint64(size) > uint64(len(d.data)-d.offset) {
				return nil, errors.New("gs: truncated binary value")
			}
			values = append(values, B(bytes.Clone(d.data[d.offset:d.offset+int(size)])))
			d.offset += int(size)
		case '[':
			child, err := d.parse(depth+1, true)
			if err != nil {
				return nil, err
			}
			values = append(values, L(child...))
		default:
			return nil, fmt.Errorf("gs: unsupported data tag 0x%02x", tag)
		}
	}
	if nested {
		return nil, errors.New("gs: unterminated nested list")
	}
	return values, nil
}

// Encode renders a GS data list.
func Encode(values []Value) ([]byte, error) {
	e := encoder{}
	if err := e.render(values, 0); err != nil {
		return nil, err
	}
	return e.out, nil
}

type encoder struct {
	out   []byte
	items int
}

func (e *encoder) render(values []Value, depth int) error {
	if depth > MaxDepth {
		return errTooDeep
	}
	for _, value := range values {
		e.items++
		if e.items > MaxItems {
			return errTooMany
		}
		switch value.Kind {
		case String:
			if strings.IndexByte(value.Text, 0) >= 0 {
				return errors.New("gs: strings cannot contain NUL")
			}
			e.out = append(e.out, 's')
			e.out = append(e.out, value.Text...)
			e.out = append(e.out, 0)
		case Binary:
			if len(value.Bytes) > MaxPayload {
				return errTooLarge
			}
			e.out = append(e.out, 'b')
			e.out = binary.BigEndian.AppendUint32(e.out, uint32(len(value.Bytes)))
			e.out = append(e.out, value.Bytes...)
		case List:
			e.out = append(e.out, '[')
			if err := e.render(value.Items, depth+1); err != nil {
				return err
			}
			e.out = append(e.out, ']')
		default:
			return errors.New("gs: values must be strings, binary, or lists")
		}
		if len(e.out) > MaxPayload {
			return errTooLarge
		}
	}
	return nil
}
