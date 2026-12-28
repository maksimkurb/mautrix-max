package maxgo

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"testing"

	"github.com/pierrec/lz4/v4"
	"github.com/vmihailenco/msgpack/v5"
)

func TestPacketRoundTrip(t *testing.T) {
	data, err := EncodePacket(CmdRequest, 65535, 288, map[string]any{"id": NewMaxID(-10000000000001), "text": "привет"})
	if err != nil {
		t.Fatal(err)
	}
	pkt, err := DecodePacket(data)
	if err != nil {
		t.Fatal(err)
	}
	body := toMap(pkt.Payload)
	if pkt.Seq != 65535 || pkt.Opcode != 288 || toInt(body["id"]) != -10000000000001 || toStr(body["text"]) != "привет" {
		t.Fatalf("unexpected packet: %+v", pkt)
	}
}

func frame(flags byte, body []byte) []byte {
	data := make([]byte, headerSize, headerSize+len(body))
	binary.BigEndian.PutUint32(data[6:10], uint32(len(body)))
	data[1], data[6] = CmdResponse, flags
	return append(data, body...)
}

func TestCompressedPacket(t *testing.T) {
	// Compresses about 200:1, so that growing the buffer is tested too.
	text := bytes.Repeat([]byte("a"), 1<<20)
	body, _ := msgpack.Marshal(map[string]any{"text": string(text)})
	compressed := make([]byte, lz4.CompressBlockBound(len(body)))
	n, err := lz4.CompressBlock(body, compressed, nil)
	if err != nil {
		t.Fatal(err)
	}
	pkt, err := DecodePacket(frame(1, compressed[:n]))
	if err != nil {
		t.Fatal(err)
	} else if len(toStr(toMap(pkt.Payload)["text"])) != len(text) {
		t.Fatal("text doesn't match")
	}
}

func TestMalformedPackets(t *testing.T) {
	for name, data := range map[string][]byte{
		"short":      {1, 2, 3},
		"truncated":  frame(0, []byte("abc"))[:headerSize+1],
		"huge array": frame(0, []byte{0xdd, 0xff, 0xff, 0xff, 0xff}),
		"huge map":   frame(0, []byte{0xdf, 0xff, 0xff, 0xff, 0xff}),
		"deep":       frame(0, bytes.Repeat([]byte{0x91}, 100000)),
		"bad lz4":    frame(1, []byte{0xff, 0xff, 0xff}),
	} {
		if _, err := DecodePacket(data); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func FuzzDecodePacket(f *testing.F) {
	f.Add(frame(0, []byte{0x81, 0xa1, 'a', 0xd4, 1, 5}))
	f.Add(frame(1, []byte{0x10, 0xc0}))
	f.Fuzz(func(_ *testing.T, data []byte) {
		pkt, err := DecodePacket(data)
		if err != nil {
			return
		}
		ParseMessageEvent(pkt)
		ParseDeleteEvent(pkt)
		ParseChatEvent(pkt)
		ParseChatUpdate(pkt)
		ParseContactUpdate(pkt)
	})
}

func TestIsPublic(t *testing.T) {
	for addr, want := range map[string]bool{
		"155.212.204.90":     true,
		"2a00:1450::1":       true,
		"127.0.0.1":          false,
		"10.0.0.1":           false,
		"192.168.55.1":       false,
		"169.254.169.254":    false,
		"100.64.0.1":         false,
		"::1":                false,
		"fd00::1":            false,
		"fe80::1":            false,
		"::ffff:10.0.0.1":    false,
		"64:ff9b::a00:1":     false,
		"2002:a00:1::1":      false,
		"0.0.0.0":            false,
		"255.255.255.255":    false,
		"::ffff:155.212.0.1": true,
	} {
		if got := isPublic(netip.MustParseAddr(addr)); got != want {
			t.Errorf("isPublic(%s) = %v", addr, got)
		}
	}
}

func TestPrivateNamesAreIgnored(t *testing.T) {
	u := parseUser(map[string]any{"id": int64(1), "names": []any{
		map[string]any{"type": "CUSTOM", "name": "Мама"},
		map[string]any{"type": "ONEME", "firstName": "Анна", "lastName": "Иванова"},
	}})
	if u.Name != "Анна Иванова" {
		t.Fatalf("got %q", u.Name)
	}
}
