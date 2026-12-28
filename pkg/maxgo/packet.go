// Package maxgo implements the parts of the MAX messenger WebSocket protocol that the bridge needs.
package maxgo

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/pierrec/lz4/v4"
	"github.com/vmihailenco/msgpack/v5"
	"github.com/vmihailenco/msgpack/v5/msgpcode"
)

const (
	headerSize   = 10
	protoVersion = 10

	// Limits for data from the network, so that a malformed packet can't exhaust memory or the stack.
	maxPayloadSize  = 1<<24 - 1
	maxDecompressed = 64 << 20
	maxDepth        = 64
	// The claimed length of a list isn't trusted: at most this many items are allocated in advance.
	preallocate = 64
)

// Command types in the packet header.
const (
	CmdRequest  = 0
	CmdResponse = 1
	CmdError    = 3
)

func init() {
	// MAX encodes IDs and timestamps as MessagePack extension type 1 wrapping an integer.
	msgpack.RegisterExt(1, (*MaxExtValue)(nil))
}

// MaxExtValue is a MAX MessagePack extension type 1 integer (IDs and timestamps).
type MaxExtValue struct {
	Value int64
}

// NewMaxID wraps an identifier or timestamp for sending.
func NewMaxID(id int64) *MaxExtValue {
	return &MaxExtValue{Value: id}
}

// MarshalMsgpack encodes the value as int32 when it fits, otherwise as int64.
func (v *MaxExtValue) MarshalMsgpack() ([]byte, error) {
	if v.Value >= math.MinInt32 && v.Value <= math.MaxInt32 {
		return msgpack.Marshal(int32(v.Value))
	}
	return msgpack.Marshal(v.Value)
}

// UnmarshalMsgpack decodes a MessagePack-encoded or raw big-endian integer.
func (v *MaxExtValue) UnmarshalMsgpack(b []byte) error {
	v.Value = 0
	if len(b) == 0 {
		return nil
	}
	var raw int64
	if err := msgpack.Unmarshal(b, &raw); err == nil {
		v.Value = raw
		return nil
	}
	switch len(b) {
	case 8:
		v.Value = int64(binary.BigEndian.Uint64(b))
	case 4:
		v.Value = int64(int32(binary.BigEndian.Uint32(b)))
	case 2:
		v.Value = int64(int16(binary.BigEndian.Uint16(b)))
	case 1:
		v.Value = int64(int8(b[0]))
	}
	return nil
}

// Packet is a decoded WebSocket frame.
type Packet struct {
	Cmd     uint8
	Seq     uint16
	Opcode  int16
	Payload any
}

// EncodePacket packs a header and a MessagePack payload into a binary frame.
func EncodePacket(cmd uint8, seq uint16, opcode int16, payload any) ([]byte, error) {
	var body []byte
	if payload != nil {
		var err error
		if body, err = msgpack.Marshal(payload); err != nil {
			return nil, fmt.Errorf("failed to marshal payload: %w", err)
		}
	}
	if len(body) > maxPayloadSize {
		return nil, errors.New("payload is too large")
	}
	packet := make([]byte, headerSize, headerSize+len(body))
	// The length takes the low 24 bits, the high byte holds the compression flag (0 = not compressed).
	binary.BigEndian.PutUint32(packet[6:10], uint32(len(body)))
	packet[0] = protoVersion
	packet[1] = cmd
	binary.BigEndian.PutUint16(packet[2:4], seq)
	binary.BigEndian.PutUint16(packet[4:6], uint16(opcode))
	return append(packet, body...), nil
}

// DecodePacket parses a frame. The returned errors never contain payload data.
func DecodePacket(data []byte) (*Packet, error) {
	if len(data) < headerSize {
		return nil, fmt.Errorf("packet too short: %d bytes", len(data))
	}
	pkt := &Packet{
		Cmd:    data[1],
		Seq:    binary.BigEndian.Uint16(data[2:4]),
		Opcode: int16(binary.BigEndian.Uint16(data[4:6])),
	}
	compressed := data[6] != 0
	length := int(binary.BigEndian.Uint32(data[6:10]) & maxPayloadSize)
	body := data[headerSize:]
	if length == 0 {
		return pkt, nil
	} else if len(body) < length {
		return pkt, fmt.Errorf("packet truncated: %d of %d bytes", len(body), length)
	}
	body = body[:length]
	if compressed {
		var err error
		if body, err = decompress(body); err != nil {
			return pkt, err
		}
	}
	reader := bytes.NewReader(body)
	var err error
	pkt.Payload, err = decodeAny(msgpack.NewDecoder(reader), len(body), 0)
	if err != nil {
		return pkt, fmt.Errorf("failed to decode payload: %w", err)
	}
	return pkt, nil
}

// decompress unpacks a raw LZ4 block. MAX doesn't send the original size, so growing buffers are tried.
func decompress(src []byte) ([]byte, error) {
	for size := max(len(src)*4, 4096); ; size *= 2 {
		size = min(size, maxDecompressed)
		dst := make([]byte, size)
		if n, err := lz4.UncompressBlock(src, dst); err == nil {
			return dst[:n], nil
		} else if size == maxDecompressed || size/256 > len(src) {
			// LZ4 can't compress better than 255:1, so a bigger buffer won't help.
			return nil, fmt.Errorf("failed to decompress payload: %w", err)
		}
	}
}

// decodeAny decodes a value and turns all map keys into strings.
func decodeAny(dec *msgpack.Decoder, limit, depth int) (any, error) {
	if depth > maxDepth {
		return nil, errors.New("payload is nested too deeply")
	}
	code, err := dec.PeekCode()
	if err != nil {
		return nil, err
	}
	switch {
	case msgpcode.IsFixedMap(code) || code == msgpcode.Map16 || code == msgpcode.Map32:
		n, err := dec.DecodeMapLen()
		if err != nil {
			return nil, err
		} else if n > limit {
			return nil, errors.New("map is longer than the payload")
		}
		res := make(map[string]any, min(n, preallocate))
		for range n {
			key, err := decodeAny(dec, limit, depth+1)
			if err != nil {
				return nil, err
			}
			if res[keyString(key)], err = decodeAny(dec, limit, depth+1); err != nil {
				return nil, err
			}
		}
		return res, nil
	case msgpcode.IsFixedArray(code) || code == msgpcode.Array16 || code == msgpcode.Array32:
		n, err := dec.DecodeArrayLen()
		if err != nil {
			return nil, err
		} else if n > limit {
			return nil, errors.New("array is longer than the payload")
		}
		res := make([]any, 0, min(n, preallocate))
		for range n {
			item, err := decodeAny(dec, limit, depth+1)
			if err != nil {
				return nil, err
			}
			res = append(res, item)
		}
		return res, nil
	default:
		return dec.DecodeInterface()
	}
}

func keyString(key any) string {
	switch v := key.(type) {
	case string:
		return v
	case *MaxExtValue:
		return fmt.Sprint(v.Value)
	default:
		return fmt.Sprint(v)
	}
}
