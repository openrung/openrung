// SPDX-License-Identifier: MPL-2.0

package sdkcore

import (
	"bufio"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	// proxyHandshakeTimeout bounds the proxy protocol's own exchange, before
	// any destination is involved.
	proxyHandshakeTimeout = 30 * time.Second
	// proxyHandshakeLimit bounds what a client may send before it has
	// authenticated and named a destination.
	proxyHandshakeLimit = 16 << 10
)

// proxy is the SDK's application-facing listener: one loopback port that
// speaks HTTP CONNECT and SOCKS5 and refuses anything that does not present
// the credentials generated for this process. It is created once and never
// closed. With no session it carries everything direct, so the application's
// networking does not depend on the rest of the SDK.
type proxy struct {
	listener net.Listener
	username string
	password string

	// session is the routing policy and relay connection in force, nil while
	// the SDK is stopped.
	session atomic.Pointer[session]

	// dialDirect opens a connection on the device's own network.
	dialDirect func(network, address string, timeout time.Duration) (net.Conn, error)

	timing timing
}

// timing is every deadline the proxy applies to a destination. A dial through
// the tunnel returns before the relay is contacted, so the relay path cannot
// rely on a dial error: it has deadlines of its own here.
type timing struct {
	// directDial bounds opening the direct connection to a declared host.
	directDial time.Duration
	// plainDial bounds opening a connection to an undeclared host.
	plainDial time.Duration
	// firstByte bounds the wait for the first byte from a declared host on
	// the direct path, counted from the application's first byte.
	firstByte time.Duration
	// earlyReset is the opening stretch of a direct connection in which a
	// reset counts as the path being refused. Later resets are ordinary: an
	// idle connection cut by a middlebox says nothing about the host.
	earlyReset time.Duration
	// relayFirstByte bounds the wait for the first byte through a relay,
	// counted from the first byte sent into the tunnel.
	relayFirstByte time.Duration
	// halfClose is how long a relayed connection is kept after the
	// application has finished sending. A tunnel connection cannot be
	// half-closed, so the rest of the response gets this long.
	halfClose time.Duration
}

var defaultTiming = timing{
	directDial:     5 * time.Second,
	plainDial:      30 * time.Second,
	firstByte:      5 * time.Second,
	earlyReset:     10 * time.Second,
	relayFirstByte: 15 * time.Second,
	halfClose:      30 * time.Second,
}

func newProxy() (*proxy, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("bind the loopback proxy: %w", err)
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("generate the proxy credentials: %w", err)
	}
	return &proxy{
		listener: listener,
		username: hex.EncodeToString(secret[:16]),
		password: hex.EncodeToString(secret[16:]),
		dialDirect: func(network, address string, timeout time.Duration) (net.Conn, error) {
			return net.DialTimeout(network, address, timeout)
		},
		timing: defaultTiming,
	}, nil
}

func (p *proxy) endpoint() Endpoint {
	return Endpoint{
		Host:     "127.0.0.1",
		Port:     p.listener.Addr().(*net.TCPAddr).Port,
		Username: p.username,
		Password: p.password,
	}
}

func (p *proxy) serve() {
	for {
		conn, err := p.listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// A transient accept failure (descriptor exhaustion, for one)
			// must not end the proxy for the rest of the process.
			time.Sleep(50 * time.Millisecond)
			continue
		}
		go p.handle(conn)
	}
}

func (p *proxy) authorized(username, password string) bool {
	userOK := subtle.ConstantTimeCompare([]byte(username), []byte(p.username))
	passOK := subtle.ConstantTimeCompare([]byte(password), []byte(p.password))
	return userOK&passOK == 1
}

// request is a destination an authenticated client asked for, and how to
// answer it in the client's protocol.
type request struct {
	host string
	port int
	// accept tells the client the connection is open. After it the
	// connection carries the application's bytes and nothing else.
	accept func() error
	// refuse tells the client the connection could not be opened.
	refuse func(cause error)
}

func (r request) address() string { return net.JoinHostPort(r.host, strconv.Itoa(r.port)) }

// handle runs the proxy protocol for one client connection and then carries
// it. Nothing is dialed, and no policy is consulted, before the client has
// presented the credentials.
func (p *proxy) handle(client net.Conn) {
	_ = client.SetDeadline(time.Now().Add(proxyHandshakeTimeout))
	limited := &io.LimitedReader{R: client, N: proxyHandshakeLimit}
	reader := bufio.NewReader(limited)

	first, err := reader.Peek(1)
	if err != nil {
		_ = client.Close()
		return
	}
	var req request
	var ok bool
	if first[0] == socksVersion {
		req, ok = p.socksHandshake(client, reader)
	} else {
		req, ok = p.httpHandshake(client, reader)
	}
	if !ok {
		_ = client.Close()
		return
	}
	_ = client.SetDeadline(time.Time{})

	// A client may send application bytes right behind its request. Whatever
	// the handshake reader already holds belongs to the application stream.
	app := client
	if buffered := reader.Buffered(); buffered > 0 {
		early, _ := reader.Peek(buffered)
		app = &prefixedConn{Conn: client, prefix: append([]byte(nil), early...)}
	}
	p.carry(app, req)
}

// prefixedConn returns bytes the handshake reader had already taken off the
// connection before it reads from the connection again.
type prefixedConn struct {
	net.Conn
	prefix []byte
}

func (c *prefixedConn) Read(b []byte) (int, error) {
	if len(c.prefix) > 0 {
		n := copy(b, c.prefix)
		c.prefix = c.prefix[n:]
		return n, nil
	}
	return c.Conn.Read(b)
}

// httpHandshake serves one HTTP request. Only CONNECT opens a connection.
func (p *proxy) httpHandshake(client net.Conn, reader *bufio.Reader) (request, bool) {
	httpRequest, err := http.ReadRequest(reader)
	if err != nil {
		return request{}, false
	}
	respond := func(status int, headers ...string) {
		var response strings.Builder
		fmt.Fprintf(&response, "HTTP/1.1 %d %s\r\n", status, http.StatusText(status))
		for _, header := range headers {
			response.WriteString(header + "\r\n")
		}
		response.WriteString("Content-Length: 0\r\nConnection: close\r\n\r\n")
		_, _ = io.WriteString(client, response.String())
	}
	username, password, presented := proxyBasicAuth(httpRequest.Header.Get("Proxy-Authorization"))
	if !presented || !p.authorized(username, password) {
		respond(http.StatusProxyAuthRequired, `Proxy-Authenticate: Basic realm="openrung"`)
		return request{}, false
	}
	if httpRequest.Method != http.MethodConnect {
		// A request for an http:// URL in absolute form would have to be
		// parsed and forwarded request by request. This proxy only opens
		// connections; SOCKS5 on the same port carries plain HTTP.
		respond(http.StatusMethodNotAllowed, "Allow: CONNECT")
		return request{}, false
	}
	host, portText, err := net.SplitHostPort(httpRequest.Host)
	if err != nil {
		respond(http.StatusBadRequest)
		return request{}, false
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 || host == "" {
		respond(http.StatusBadRequest)
		return request{}, false
	}
	return request{
		host: host,
		port: port,
		accept: func() error {
			_, err := io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n")
			return err
		},
		refuse: func(cause error) {
			status := http.StatusBadGateway
			if isTimeout(cause) {
				status = http.StatusGatewayTimeout
			}
			respond(status)
		},
	}, true
}

func proxyBasicAuth(header string) (username, password string, ok bool) {
	const prefix = "basic "
	if len(header) < len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return "", "", false
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(header[len(prefix):]))
	if err != nil {
		return "", "", false
	}
	return strings.Cut(string(decoded), ":")
}

// SOCKS5 (RFC 1928) with username and password authentication (RFC 1929).
const (
	socksVersion          = 0x05
	socksAuthVersion      = 0x01
	socksMethodPassword   = 0x02
	socksMethodNone       = 0xff
	socksCommandConnect   = 0x01
	socksAddressIPv4      = 0x01
	socksAddressDomain    = 0x03
	socksAddressIPv6      = 0x04
	socksReplyOK          = 0x00
	socksReplyFailure     = 0x01
	socksReplyNetUnreach  = 0x03
	socksReplyHostUnreach = 0x04
	socksReplyRefused     = 0x05
	socksReplyBadCommand  = 0x07
	socksReplyBadAddress  = 0x08
)

// socksHandshake negotiates SOCKS5. The only method accepted is username and
// password, and the only command CONNECT.
func (p *proxy) socksHandshake(client net.Conn, reader *bufio.Reader) (request, bool) {
	header := make([]byte, 2)
	if _, err := io.ReadFull(reader, header); err != nil {
		return request{}, false
	}
	methods := make([]byte, int(header[1]))
	if _, err := io.ReadFull(reader, methods); err != nil {
		return request{}, false
	}
	offered := false
	for _, method := range methods {
		offered = offered || method == socksMethodPassword
	}
	if !offered {
		_, _ = client.Write([]byte{socksVersion, socksMethodNone})
		return request{}, false
	}
	if _, err := client.Write([]byte{socksVersion, socksMethodPassword}); err != nil {
		return request{}, false
	}

	if _, err := io.ReadFull(reader, header); err != nil || header[0] != socksAuthVersion {
		return request{}, false
	}
	username := make([]byte, int(header[1]))
	if _, err := io.ReadFull(reader, username); err != nil {
		return request{}, false
	}
	length := make([]byte, 1)
	if _, err := io.ReadFull(reader, length); err != nil {
		return request{}, false
	}
	password := make([]byte, int(length[0]))
	if _, err := io.ReadFull(reader, password); err != nil {
		return request{}, false
	}
	if !p.authorized(string(username), string(password)) {
		_, _ = client.Write([]byte{socksAuthVersion, 0x01})
		return request{}, false
	}
	if _, err := client.Write([]byte{socksAuthVersion, 0x00}); err != nil {
		return request{}, false
	}

	reply := func(code byte) error {
		// The bound address is not meaningful for a proxy that may carry the
		// connection on another path; clients ignore it.
		_, err := client.Write([]byte{socksVersion, code, 0x00, socksAddressIPv4, 0, 0, 0, 0, 0, 0})
		return err
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(reader, head); err != nil || head[0] != socksVersion {
		return request{}, false
	}
	var host string
	switch head[3] {
	case socksAddressIPv4, socksAddressIPv6:
		size := net.IPv4len
		if head[3] == socksAddressIPv6 {
			size = net.IPv6len
		}
		address := make([]byte, size)
		if _, err := io.ReadFull(reader, address); err != nil {
			return request{}, false
		}
		host = net.IP(address).String()
	case socksAddressDomain:
		if _, err := io.ReadFull(reader, length); err != nil {
			return request{}, false
		}
		name := make([]byte, int(length[0]))
		if _, err := io.ReadFull(reader, name); err != nil {
			return request{}, false
		}
		host = string(name)
	default:
		_ = reply(socksReplyBadAddress)
		return request{}, false
	}
	portBytes := make([]byte, 2)
	if _, err := io.ReadFull(reader, portBytes); err != nil {
		return request{}, false
	}
	port := int(binary.BigEndian.Uint16(portBytes))
	if head[1] != socksCommandConnect {
		_ = reply(socksReplyBadCommand)
		return request{}, false
	}
	if host == "" || port == 0 {
		_ = reply(socksReplyBadAddress)
		return request{}, false
	}
	return request{
		host:   host,
		port:   port,
		accept: func() error { return reply(socksReplyOK) },
		refuse: func(cause error) { _ = reply(socksReplyCode(cause)) },
	}, true
}

func socksReplyCode(cause error) byte {
	var errno syscall.Errno
	if errors.As(cause, &errno) {
		switch errno {
		case syscall.ECONNREFUSED:
			return socksReplyRefused
		case syscall.ENETUNREACH:
			return socksReplyNetUnreach
		case syscall.EHOSTUNREACH:
			return socksReplyHostUnreach
		}
	}
	var dnsError *net.DNSError
	if errors.As(cause, &dnsError) || isTimeout(cause) {
		return socksReplyHostUnreach
	}
	return socksReplyFailure
}

func isTimeout(err error) bool {
	var netError net.Error
	return errors.As(err, &netError) && netError.Timeout()
}
