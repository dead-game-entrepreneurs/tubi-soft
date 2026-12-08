// Package gs implements the Ubisoft Game Service wire layer shared by every
// title: the six-byte frame header, typed data lists, the XOR message transform,
// and the legacy RSA/Blowfish key exchange formats.
package gs

import (
	"errors"
	"fmt"
	"io"
)

const (
	HeaderSize   = 6
	MaxFrameSize = 3_000_000
)

var errFrameLength = errors.New("gs: invalid frame length")

// Header is the six-byte GS frame header. Size includes the header itself.
type Header struct {
	Size        int
	Property    int
	Priority    int
	MessageType int
	Sender      int
	Receiver    int
}

func DecodeHeader(data []byte) (Header, error) {
	if len(data) != HeaderSize {
		return Header{}, errors.New("gs: header must be six bytes")
	}
	size := int(data[0])<<16 | int(data[1])<<8 | int(data[2])
	if size < HeaderSize || size > MaxFrameSize {
		return Header{}, errFrameLength
	}
	return Header{
		Size:        size,
		Property:    int(data[3] >> 6),
		Priority:    int(data[3] & 0x3f),
		MessageType: int(data[4]),
		Sender:      int(data[5] >> 4),
		Receiver:    int(data[5] & 0x0f),
	}, nil
}

func (h Header) Encode() ([]byte, error) {
	if h.Size < HeaderSize || h.Size > MaxFrameSize {
		return nil, errFrameLength
	}
	if h.Property < 0 || h.Property > 3 || h.Priority < 0 || h.Priority > 63 ||
		h.MessageType < 0 || h.MessageType > 255 ||
		h.Sender < 0 || h.Sender > 15 || h.Receiver < 0 || h.Receiver > 15 {
		return nil, errors.New("gs: header field is out of range")
	}
	return []byte{
		byte(h.Size >> 16), byte(h.Size >> 8), byte(h.Size),
		byte(h.Property<<6 | h.Priority), byte(h.MessageType), byte(h.Sender<<4 | h.Receiver),
	}, nil
}

// ReadFrame reads one frame, rejecting a declared size above maximum before
// reading its body.
func ReadFrame(r io.Reader, maximum int) (Header, []byte, error) {
	var raw [HeaderSize]byte
	if _, err := io.ReadFull(r, raw[:]); err != nil {
		return Header{}, nil, err
	}
	header, err := DecodeHeader(raw[:])
	if err != nil {
		return Header{}, nil, err
	}
	if header.Size > maximum {
		return Header{}, nil, fmt.Errorf("gs: frame exceeds listener resource limit")
	}
	body := make([]byte, header.Size-HeaderSize)
	if _, err = io.ReadFull(r, body); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return Header{}, nil, err
	}
	return header, body, nil
}

// ResponseHeader addresses a reply to request: sender and receiver swap, the
// priority is kept, and the property is cleared. messageType < 0 keeps the
// request's message type.
func ResponseHeader(request Header, payloadSize, messageType int) Header {
	if messageType < 0 {
		messageType = request.MessageType
	}
	return Header{
		Size:        HeaderSize + payloadSize,
		Priority:    request.Priority,
		MessageType: messageType,
		Sender:      request.Receiver,
		Receiver:    request.Sender,
	}
}

// MakeFrame encodes fields as an XOR-transformed reply to request.
func MakeFrame(request Header, fields []Value) ([]byte, error) {
	encoded, err := Encode(fields)
	if err != nil {
		return nil, err
	}
	payload, err := XOREncrypt(encoded)
	if err != nil {
		return nil, err
	}
	header, err := ResponseHeader(request, len(payload), -1).Encode()
	if err != nil {
		return nil, err
	}
	return append(header, payload...), nil
}
