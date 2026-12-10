// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package lab

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Every hostname is a backend of the internet stand-in. This file is what a
// scenario uses to see a backend from the inside: what reached it and from
// which address, and a way to make one hostname misbehave.

// Fault is a way a backend misbehaves.
type Fault string

const (
	// Silent accepts a connection, reads whatever it is sent and never sends
	// a byte: an HTTP request gets no response and a TLS ClientHello no
	// ServerHello. The sender sees a request that is never answered.
	Silent Fault = "silent"
	// HalfHandshake answers a TLS ClientHello with the beginning of a
	// ServerHello and then resets the connection. Plain HTTP is served as
	// usual.
	HalfHandshake Fault = "half-handshake"
)

// brokenBackend is one hostname misbehaving towards one address.
type brokenBackend struct {
	Host  string `json:"host"`
	From  string `json:"from"` // empty: towards every address
	Fault Fault  `json:"fault"`
}

// brokenBackendsPath lists the broken backends. Every node shares the
// container's filesystem, so the stand-in reads the file for each connection
// and a change takes effect at once.
const brokenBackendsPath = RunDir + "/broken-backends.json"

// BreakBackend makes a hostname misbehave towards connections from one
// address, or from every address when from is empty. Naming the address a
// user's traffic leaves from breaks the user's own path to the backend and
// leaves the path through a relay working. MendBackends undoes it.
func BreakBackend(host, from string, fault Fault) error {
	if host == "" {
		return errors.New("a broken backend needs a hostname")
	}
	if fault != Silent && fault != HalfHandshake {
		return fmt.Errorf("unknown fault %q (want %s or %s)", fault, Silent, HalfHandshake)
	}
	broken := append(brokenBackends(), brokenBackend{Host: strings.ToLower(host), From: from, Fault: fault})
	data, err := json.Marshal(broken)
	if err != nil {
		return err
	}
	// Renamed into place, so the stand-in never reads half a file.
	if err := os.WriteFile(brokenBackendsPath+".new", data, 0o644); err != nil {
		return err
	}
	return os.Rename(brokenBackendsPath+".new", brokenBackendsPath)
}

// MendBackends makes every backend behave again.
func MendBackends() error {
	if err := os.Remove(brokenBackendsPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func brokenBackends() []brokenBackend {
	data, err := os.ReadFile(brokenBackendsPath)
	if err != nil {
		return nil
	}
	var broken []brokenBackend
	_ = json.Unmarshal(data, &broken)
	return broken
}

// DescribeBackends lists the broken backends, for `lab status`.
func DescribeBackends() string {
	var b strings.Builder
	for _, broken := range brokenBackends() {
		from := broken.From
		if from == "" {
			from = "anywhere"
		}
		fmt.Fprintf(&b, "%-10s %s towards %s\n", broken.Fault, broken.Host, from)
	}
	return b.String()
}

// faultFor returns how host misbehaves towards a connection from an address,
// or "" when it behaves.
func faultFor(host, from string) Fault {
	for _, broken := range brokenBackends() {
		if broken.Host == host && (broken.From == "" || broken.From == from) {
			return broken.Fault
		}
	}
	return ""
}

// seenPrefix starts every line the stand-in logs about something a backend
// received.
const seenPrefix = "lab internet: "

func logSeen(kind, what, from string) {
	fmt.Printf("%s%s %s from %s\n", seenPrefix, kind, what, from)
}

// backendHost is a request's hostname the way faults and the log name it.
func backendHost(host string) string {
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	return strings.ToLower(host)
}

// backend logs every HTTP request before serving it, and leaves a request to
// a silent backend unanswered until the client gives up.
func backend(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		from, _, _ := net.SplitHostPort(r.RemoteAddr)
		host, scheme := backendHost(r.Host), "http"
		if r.TLS != nil {
			scheme = "https"
		}
		// The URL as the client wrote it: with the port when it named one.
		logSeen("request", r.Method+" "+scheme+"://"+strings.ToLower(r.Host)+r.URL.Path, from)
		// Over TLS a silent backend never gets as far as a request.
		if r.TLS == nil && faultFor(host, from) == Silent {
			<-r.Context().Done()
			panic(http.ErrAbortHandler)
		}
		next.ServeHTTP(w, r)
	})
}

// partialServerHello is the beginning of a TLS ServerHello: the record
// header, the handshake header, the version and the first bytes of the
// random. The lengths announce a full message that never comes.
var partialServerHello = []byte{
	0x16, 0x03, 0x03, 0x00, 0x7a, // handshake record, 122 bytes
	0x02, 0x00, 0x00, 0x76, // ServerHello, 118 bytes
	0x03, 0x03, // version
	0x4f, 0x70, 0x65, 0x6e, 0x52, 0x75, 0x6e, 0x67, // random, cut short
}

// halfHandshakePause separates the partial ServerHello from the reset, so the
// client has read the bytes before the reset arrives. Sent back to back, a
// client may see only the reset, which is a different situation: a refused
// connection that delivered nothing.
const halfHandshakePause = 200 * time.Millisecond

// breakHandshake logs every TLS ClientHello and applies the named host's
// fault to the connection. It returns nil when the handshake should go on.
func breakHandshake(hello *tls.ClientHelloInfo) error {
	from, _, _ := net.SplitHostPort(hello.Conn.RemoteAddr().String())
	host := backendHost(hello.ServerName)
	logSeen("hello", host, from)
	fault := faultFor(host, from)
	switch fault {
	case Silent:
		// Returning now would send an alert. Stay quiet until the client
		// gives up.
		_, _ = io.Copy(io.Discard, hello.Conn)
	case HalfHandshake:
		_, _ = hello.Conn.Write(partialServerHello)
		time.Sleep(halfHandshakePause)
		if tcp, ok := hello.Conn.(*net.TCPConn); ok {
			_ = tcp.SetLinger(0) // close with a reset
		}
		_ = hello.Conn.Close()
	default:
		return nil
	}
	return fmt.Errorf("%s is %s towards %s", host, fault, from)
}

// Seen is one thing a backend received, as the internet stand-in logged it.
type Seen struct {
	// Kind is "hello" for a TLS ClientHello and "request" for an HTTP
	// request. A request over HTTPS is seen twice: its connection's hello,
	// then the request.
	Kind string
	// Request is the method and URL of a request, such as
	// "GET https://example.org/ip", with the port when the client named
	// one. Empty for a hello.
	Request string
	// From is the address the connection came from: the user's router for
	// direct traffic, a relay's exit address for relayed traffic.
	From string
}

// BackendSaw returns what a hostname's backend received since a log offset
// (see LogSize("internet")), in order.
func BackendSaw(host string, since int64) ([]Seen, error) {
	log, err := ReadLog("internet", since)
	if err != nil {
		return nil, err
	}
	host = strings.ToLower(host)
	var seen []Seen
	for _, line := range strings.Split(log, "\n") {
		rest, ok := strings.CutPrefix(line, seenPrefix)
		if !ok {
			continue
		}
		what, from, ok := strings.Cut(rest, " from ")
		if !ok {
			continue
		}
		kind, subject, _ := strings.Cut(what, " ")
		switch kind {
		case "hello":
			if subject == host {
				seen = append(seen, Seen{Kind: kind, From: from})
			}
		case "request":
			_, target, _ := strings.Cut(subject, " ")
			if parsed, err := url.Parse(target); err == nil && parsed.Hostname() == host {
				seen = append(seen, Seen{Kind: kind, Request: subject, From: from})
			}
		}
	}
	return seen, nil
}
