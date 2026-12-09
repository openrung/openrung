// SPDX-License-Identifier: MPL-2.0

package sdkcore

import (
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"testing"
)

// helloExtension encodes one ClientHello extension.
func helloExtension(kind uint16, data []byte) []byte {
	out := binary.BigEndian.AppendUint16(nil, kind)
	out = binary.BigEndian.AppendUint16(out, uint16(len(data)))
	return append(out, data...)
}

// helloBody encodes a ClientHello message body with the given extensions.
// With withExtensions false the extensions block is left out altogether.
func helloBody(withExtensions bool, extensions ...[]byte) []byte {
	body := []byte{0x03, 0x03}                             // legacy_version
	body = append(body, bytes.Repeat([]byte{0xab}, 32)...) // random
	body = append(body, 32)                                // session ID
	body = append(body, bytes.Repeat([]byte{0xcd}, 32)...)
	body = append(body, 0x00, 0x04, 0x13, 0x01, 0x13, 0x02) // cipher suites
	body = append(body, 0x01, 0x00)                         // compression
	if !withExtensions {
		return body
	}
	var block []byte
	for _, extension := range extensions {
		block = append(block, extension...)
	}
	body = binary.BigEndian.AppendUint16(body, uint16(len(block)))
	return append(body, block...)
}

// helloRecord wraps a ClientHello body in its handshake header and one TLS
// record.
func helloRecord(body []byte) []byte {
	message := []byte{0x01, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}
	message = append(message, body...)
	record := []byte{0x16, 0x03, 0x01, byte(len(message) >> 8), byte(len(message))}
	return append(record, message...)
}

var (
	extServerName = helloExtension(0, []byte{0x00, 0x0e, 0x00, 0x00, 0x0b, 'a', 'p', 'i', '.', 'e', 'x', 'a', 'm', 'p', 'l', 'e'})
	extVersions   = helloExtension(43, []byte{0x02, 0x03, 0x04})
	extEarlyData  = helloExtension(42, nil)
)

// testClientHello is a well-formed ClientHello in one record.
func testClientHello() []byte {
	return helloRecord(helloBody(true, extServerName, extVersions))
}

// realClientHello is what crypto/tls sends first.
func realClientHello(t *testing.T) []byte {
	t.Helper()
	near, far := net.Pipe()
	defer near.Close()
	defer far.Close()
	go func() {
		_ = tls.Client(near, &tls.Config{ServerName: "api.example"}).Handshake()
	}()
	header := make([]byte, 5)
	if _, err := io.ReadFull(far, header); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, int(header[3])<<8|int(header[4]))
	if _, err := io.ReadFull(far, payload); err != nil {
		t.Fatal(err)
	}
	return append(header, payload...)
}

func TestParseClientHelloAcceptsOnlyALoneCompleteHello(t *testing.T) {
	hello := testClientHello()
	for name, record := range map[string][]byte{
		"crafted":       hello,
		"crypto/tls":    realClientHello(t),
		"no extensions": helloRecord(helloBody(false)),
	} {
		verdict, n := parseClientHello(record)
		if verdict != helloComplete || n != len(record) {
			t.Errorf("%s: verdict %d, n %d, want complete and %d", name, verdict, n, len(record))
		}
	}

	// Bytes behind the record are not part of it.
	verdict, n := parseClientHello(append(append([]byte(nil), hello...), "more"...))
	if verdict != helloComplete || n != len(hello) {
		t.Errorf("with trailing bytes: verdict %d, n %d, want complete and %d", verdict, n, len(hello))
	}

	// Every proper prefix is a hello that has not finished arriving.
	for cut := 0; cut < len(hello); cut++ {
		if verdict, _ := parseClientHello(hello[:cut]); verdict != helloIncomplete {
			t.Fatalf("prefix of %d bytes: verdict %d, want incomplete", cut, verdict)
		}
	}
}

func TestParseClientHelloRefusesEverythingElse(t *testing.T) {
	hello := testClientHello()
	mutated := func(change func(record []byte)) []byte {
		record := append([]byte(nil), hello...)
		change(record)
		return record
	}
	body := helloBody(true, extServerName, extVersions)
	// One ClientHello cut into two records.
	message := append([]byte{0x01, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}, body...)
	half := len(message) / 2
	split := append([]byte{0x16, 0x03, 0x01, byte(half >> 8), byte(half)}, message[:half]...)
	split = append(split, 0x16, 0x03, 0x01, byte((len(message)-half)>>8), byte(len(message)-half))
	split = append(split, message[half:]...)

	cases := map[string][]byte{
		"plain HTTP":                  []byte("GET / HTTP/1.1\r\nHost: api.example\r\n\r\n"),
		"one byte that is not TLS":    []byte("S"),
		"SSH banner":                  []byte("SSH-2.0-client\r\n"),
		"SSLv2 hello":                 {0x80, 0x2e, 0x01, 0x03, 0x01},
		"application data record":     mutated(func(r []byte) { r[0] = 0x17 }),
		"record version 2.x":          mutated(func(r []byte) { r[1] = 0x02 }),
		"record version 3.4":          mutated(func(r []byte) { r[2] = 0x04 }),
		"server hello":                mutated(func(r []byte) { r[5] = 0x02 }),
		"early data":                  helloRecord(helloBody(true, extServerName, extEarlyData, extVersions)),
		"duplicate extension":         helloRecord(helloBody(true, extServerName, extServerName)),
		"split over two records":      split,
		"message shorter than record": mutated(func(r []byte) { r[8]-- }),
		"message longer than record":  mutated(func(r []byte) { r[8]++ }),
		"hello version 3.0":           mutated(func(r []byte) { r[10] = 0x00 }),
		"hello version 3.4":           mutated(func(r []byte) { r[10] = 0x04 }),
		"session ID too long":         mutated(func(r []byte) { r[43] = 33 }),
		"odd cipher suite length":     mutated(func(r []byte) { r[77] = 0x03 }),
		"extensions overrun":          mutated(func(r []byte) { r[len(r)-len(extVersions)-len(extServerName)-1]++ }),
		"extension overruns block":    mutated(func(r []byte) { r[len(r)-len(extVersions)+3]++ }),
		"record too short":            {0x16, 0x03, 0x01, 0x00, 0x04, 0x01, 0x00, 0x00, 0x00},
		"record too long":             {0x16, 0x03, 0x01, 0x40, 0x01},
	}
	for name, data := range cases {
		if verdict, _ := parseClientHello(data); verdict != helloRefused {
			t.Errorf("%s: verdict %d, want refused", name, verdict)
		}
	}
}

func TestParseClientHelloRefusesAsSoonAsItCan(t *testing.T) {
	// A connection that is not TLS must not be held up waiting for more.
	for _, first := range [][]byte{{'G'}, {0x16, 0x02}, {0x16, 0x03, 0x00}, {0x16, 0x03, 0x01, 0x00, 0x05}, {0x16, 0x03, 0x01, 0x01, 0x00, 0x02}} {
		if verdict, _ := parseClientHello(first); verdict != helloRefused {
			t.Errorf("% x: verdict %d, want refused", first, verdict)
		}
	}
}
