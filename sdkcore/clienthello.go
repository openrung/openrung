// SPDX-License-Identifier: MPL-2.0

package sdkcore

// helloVerdict is what the first bytes an application sent on a connection
// are, as far as replaying them on another path is concerned.
type helloVerdict int

const (
	// helloIncomplete: every byte so far is a valid beginning of a single
	// TLS ClientHello record, and more are needed.
	helloIncomplete helloVerdict = iota
	// helloComplete: the first n bytes are exactly one TLS record holding
	// exactly one complete ClientHello that offers no early data.
	helloComplete
	// helloRefused: anything else. The bytes are never replayed.
	helloRefused
)

const (
	tlsRecordHeaderLen    = 5
	tlsHandshakeHeaderLen = 4
	tlsMaxRecordPayload   = 1 << 14
	// Version, random, and the three length-prefixed vectors at their
	// smallest: 2 + 32 + 1 + (2+2) + (1+1).
	tlsMinClientHelloBody = 41
	tlsRecordHandshake    = 0x16
	tlsHandshakeHello     = 0x01
	tlsExtensionEarlyData = 42

	// maxClientHelloLen bounds what is kept for a replay.
	maxClientHelloLen = tlsRecordHeaderLen + tlsMaxRecordPayload
)

// parseClientHello decides whether data, the bytes an application has sent so
// far, can be sent again on another path without any effect at the
// destination. Only one thing can: a lone TLS ClientHello without early data,
// which commits a server to nothing.
//
// The parser is strict, and a doubt is a refusal. It accepts one record that
// holds the whole handshake message, checks every length in it, and refuses
// what it does not fully account for: a ClientHello split over several
// records, an SSLv2-style hello, a duplicate extension, trailing bytes inside
// the message, and the early_data extension, which announces application data
// right behind the ClientHello.
//
// On helloComplete, n is the length of the record; bytes beyond n are not
// part of it.
func parseClientHello(data []byte) (verdict helloVerdict, n int) {
	// The fixed fields are checked as soon as they arrive, so a connection
	// that is not TLS is recognised from its first byte.
	if len(data) >= 1 && data[0] != tlsRecordHandshake {
		return helloRefused, 0
	}
	if len(data) >= 2 && data[1] != 0x03 {
		return helloRefused, 0
	}
	// The record layer of a ClientHello carries 3.1, 3.2 or 3.3.
	if len(data) >= 3 && (data[2] < 0x01 || data[2] > 0x03) {
		return helloRefused, 0
	}
	if len(data) < tlsRecordHeaderLen {
		return helloIncomplete, 0
	}
	recordLen := int(data[3])<<8 | int(data[4])
	if recordLen < tlsHandshakeHeaderLen+tlsMinClientHelloBody || recordLen > tlsMaxRecordPayload {
		return helloRefused, 0
	}
	if len(data) >= tlsRecordHeaderLen+1 && data[5] != tlsHandshakeHello {
		return helloRefused, 0
	}
	if len(data) >= tlsRecordHeaderLen+tlsHandshakeHeaderLen {
		messageLen := int(data[6])<<16 | int(data[7])<<8 | int(data[8])
		// The message must fill the record exactly: no second message behind
		// it, and no continuation in a later record.
		if messageLen != recordLen-tlsHandshakeHeaderLen {
			return helloRefused, 0
		}
	}
	total := tlsRecordHeaderLen + recordLen
	if len(data) < total {
		return helloIncomplete, 0
	}
	if !validClientHelloBody(data[tlsRecordHeaderLen+tlsHandshakeHeaderLen : total]) {
		return helloRefused, 0
	}
	return helloComplete, total
}

// validClientHelloBody checks the body of a ClientHello message field by
// field and reports whether all of it is accounted for.
func validClientHelloBody(body []byte) bool {
	r := helloReader{data: body}
	version, ok := r.uint16()
	// legacy_version: TLS 1.0 to 1.2. TLS 1.3 also sends 3.3 here.
	if !ok || version < 0x0301 || version > 0x0303 {
		return false
	}
	if _, ok := r.bytes(32); !ok { // random
		return false
	}
	sessionID, ok := r.vector8()
	if !ok || len(sessionID) > 32 {
		return false
	}
	cipherSuites, ok := r.vector16()
	if !ok || len(cipherSuites) < 2 || len(cipherSuites)%2 != 0 {
		return false
	}
	compression, ok := r.vector8()
	if !ok || len(compression) < 1 {
		return false
	}
	if r.done() {
		// No extensions at all: an old client, and nothing more to check.
		return true
	}
	extensions, ok := r.vector16()
	if !ok || !r.done() {
		return false
	}
	seen := make(map[uint16]struct{})
	e := helloReader{data: extensions}
	for !e.done() {
		kind, ok := e.uint16()
		if !ok {
			return false
		}
		if _, ok := e.vector16(); !ok {
			return false
		}
		if _, duplicate := seen[kind]; duplicate {
			return false
		}
		seen[kind] = struct{}{}
		if kind == tlsExtensionEarlyData {
			return false
		}
	}
	return true
}

type helloReader struct {
	data []byte
}

func (r *helloReader) done() bool { return len(r.data) == 0 }

func (r *helloReader) bytes(n int) ([]byte, bool) {
	if len(r.data) < n {
		return nil, false
	}
	out := r.data[:n]
	r.data = r.data[n:]
	return out, true
}

func (r *helloReader) uint16() (uint16, bool) {
	b, ok := r.bytes(2)
	if !ok {
		return 0, false
	}
	return uint16(b[0])<<8 | uint16(b[1]), true
}

func (r *helloReader) vector8() ([]byte, bool) {
	b, ok := r.bytes(1)
	if !ok {
		return nil, false
	}
	return r.bytes(int(b[0]))
}

func (r *helloReader) vector16() ([]byte, bool) {
	n, ok := r.uint16()
	if !ok {
		return nil, false
	}
	return r.bytes(int(n))
}
