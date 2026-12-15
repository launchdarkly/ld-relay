package wire

import (
	"encoding/json"
	"fmt"
)

// The handshake travels as JSON in text frames so that either side can read the other's
// rejection whatever binary format the session goes on to negotiate.
//
// Every handshake message names its type in "t", like every envelope after the handshake.

// EncodeHello builds the handshake frame. It fills in the message type and protocol version,
// so a caller cannot get either wrong.
func EncodeHello(hello Hello) ([]byte, error) {
	hello.Type = TypeHello
	hello.Version = ProtocolVersion
	// The schema requires an array, and a nil slice encodes as null. Msgpack is implicit, so
	// a relay that offers nothing else sends an empty list.
	if hello.Capabilities == nil {
		hello.Capabilities = []string{}
	}
	frame, err := json.Marshal(hello)
	if err != nil {
		return nil, fmt.Errorf("megastream: cannot encode hello: %w", err)
	}
	return frame, nil
}

// DecodeHandshake decodes a text frame the server sends before the session is established.
// It returns a Welcome, a Goodbye or an ErrorMessage.
func DecodeHandshake(frame []byte) (any, error) {
	var envelope struct {
		T string `json:"t"`
	}
	if err := json.Unmarshal(frame, &envelope); err != nil {
		return nil, fmt.Errorf("megastream: cannot decode handshake frame: %w", err)
	}
	switch envelope.T {
	case TypeWelcome:
		return unmarshalHandshake[Welcome](frame)
	case TypeGoodbye:
		return unmarshalHandshake[Goodbye](frame)
	case TypeError:
		return unmarshalHandshake[ErrorMessage](frame)
	case "":
		return nil, fmt.Errorf("megastream: handshake frame names no message type")
	default:
		return nil, fmt.Errorf("megastream: unexpected handshake message %q", envelope.T)
	}
}

func unmarshalHandshake[T any](frame []byte) (any, error) {
	var msg T
	if err := json.Unmarshal(frame, &msg); err != nil {
		return nil, fmt.Errorf("megastream: cannot decode %T: %w", msg, err)
	}
	return msg, nil
}
