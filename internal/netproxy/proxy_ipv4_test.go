// SPDX-License-Identifier: MPL-2.0
package netproxy

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"
)

// recorder is an injected dialFunc that logs (network, address)
// and returns one end of a pipe instead of dialling for real.
type recorder struct {
	mu    sync.Mutex
	calls [][2]string
}

func (r *recorder) dial(_ context.Context, network, address string) (net.Conn, error) {
	r.mu.Lock()
	r.calls = append(r.calls, [2]string{network, address})
	r.mu.Unlock()
	c, _ := net.Pipe()
	return c, nil
}

func (r *recorder) last(t *testing.T) [2]string {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.calls) == 0 {
		t.Fatal("no dial recorded")
	}
	return r.calls[len(r.calls)-1]
}

func TestForceIPv4DirectDial(t *testing.T) {
	direct := Config{Mode: ModeDirect}
	cases := []struct {
		name    string
		cfg     Config
		force   bool
		network string
		address string
		want    string
	}{
		{"direct hostname pinned", direct, true, "tcp", "api.cloud.189.cn:443", "tcp4"},
		{"direct IPv4 literal pinned", direct, true, "tcp", "14.116.220.228:443", "tcp4"},
		{"not forced stays tcp", direct, false, "tcp", "api.cloud.189.cn:443", "tcp"},
		{"loopback v4 exempt", direct, true, "tcp", "127.0.0.1:7890", "tcp"},
		{"loopback v6 exempt", direct, true, "tcp", "[::1]:7890", "tcp"},
		{"localhost exempt", direct, true, "tcp", "localhost:7890", "tcp"},
		{"IPv6 literal exempt", direct, true, "tcp", "[240e:981:7102::5]:443", "tcp"},
		{"manual HTTP proxy dial exempt",
			Config{Mode: ModeManual, HTTP: "http://127.0.0.1:7890"}, true, "tcp", "127.0.0.1:7890", "tcp"},
		{"manual HTTP proxy hostname exempt",
			Config{Mode: ModeManual, HTTP: "http://proxy.example.com:7890"}, true, "tcp", "proxy.example.com:7890", "tcp"},
		{"manual HTTP proxy set, other host pinned",
			Config{Mode: ModeManual, HTTP: "http://127.0.0.1:7890"}, true, "tcp", "upload.cloud.189.cn:443", "tcp4"},
		{"manual SOCKS5 proxy dial exempt",
			Config{Mode: ModeManual, SOCKS5: "socks5://proxy.example.com:1080"}, true, "tcp", "proxy.example.com:1080", "tcp"},
		{"manual SOCKS5 proxy set, other host pinned",
			Config{Mode: ModeManual, SOCKS5: "socks5://proxy.example.com:1080"}, true, "tcp", "upload.cloud.189.cn:443", "tcp4"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recorder{}
			conn, err := dialContextFor(tc.cfg, tc.force, rec.dial, context.Background(), tc.network, tc.address)
			if err != nil {
				t.Fatalf("dialContextFor: %v", err)
			}
			conn.Close()
			if got := rec.last(t); got != [2]string{tc.want, tc.address} {
				t.Fatalf("dialled %v, want network %q address %q", got, tc.want, tc.address)
			}
		})
	}
}

// TestForceIPv4EnvProxyExempt: an env HTTP proxy's own dial keeps
// "tcp" even though the config mode is system (the s22871 Agent
// case: HTTPS_PROXY set in the service environment). The system
// detection cache is stubbed to "nothing detected" so the env
// path is what resolve/proxyCandidates see.
func TestForceIPv4EnvProxyExempt(t *testing.T) {
	sysMu.Lock()
	old := sysCache
	sysCache = &SystemProxy{}
	sysMu.Unlock()
	t.Cleanup(func() {
		sysMu.Lock()
		sysCache = old
		sysMu.Unlock()
	})
	t.Setenv("HTTPS_PROXY", "http://proxy.example.com:7890")
	t.Setenv("https_proxy", "http://proxy.example.com:7890")

	rec := &recorder{}
	cfg := Config{Mode: ModeSystem}
	conn, err := dialContextFor(cfg, true, rec.dial, context.Background(), "tcp", "proxy.example.com:7890")
	if err != nil {
		t.Fatalf("dialContextFor proxy: %v", err)
	}
	conn.Close()
	if got := rec.last(t); got[0] != "tcp" {
		t.Fatalf("env proxy dial network = %q, want tcp (exempt)", got[0])
	}

	conn, err = dialContextFor(cfg, true, rec.dial, context.Background(), "tcp", "api.cloud.189.cn:443")
	if err != nil {
		t.Fatalf("dialContextFor target: %v", err)
	}
	conn.Close()
	if got := rec.last(t); got[0] != "tcp4" {
		t.Fatalf("direct target dial network = %q, want tcp4", got[0])
	}
}

// TestForceIPv4SocksHandsHostnameToProxy runs a minimal fake
// SOCKS5 server behind a forceIPv4 transport: the SOCKS5
// CONNECT request must carry the target hostname unresolved
// (resolution is the proxy's job), never a locally resolved IP.
// The dial to the proxy itself staying unpinned is covered by
// the proxy-address exemptions in TestForceIPv4DirectDial.
func TestForceIPv4SocksHandsHostnameToProxy(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	type socksReq struct {
		atyp byte
		host string
		port uint16
	}
	reqCh := make(chan socksReq, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		// Greeting: VER, NMETHODS, METHODS...
		head := make([]byte, 2)
		if _, err := io.ReadFull(conn, head); err != nil {
			return
		}
		if _, err := io.ReadFull(conn, make([]byte, int(head[1]))); err != nil {
			return
		}
		conn.Write([]byte{0x05, 0x00}) // no auth
		// Request: VER CMD RSV ATYP ...
		req := make([]byte, 4)
		if _, err := io.ReadFull(conn, req); err != nil {
			return
		}
		var host string
		switch req[3] {
		case 0x03: // FQDN
			l := make([]byte, 1)
			io.ReadFull(conn, l)
			name := make([]byte, int(l[0]))
			io.ReadFull(conn, name)
			host = string(name)
		case 0x01:
			ip := make([]byte, 4)
			io.ReadFull(conn, ip)
			host = net.IP(ip).String()
		case 0x04:
			ip := make([]byte, 16)
			io.ReadFull(conn, ip)
			host = net.IP(ip).String()
		}
		portBuf := make([]byte, 2)
		io.ReadFull(conn, portBuf)
		reqCh <- socksReq{atyp: req[3], host: host, port: binary.BigEndian.Uint16(portBuf)}
		// Success reply with a dummy bound address, then a canned
		// HTTP response so the client request completes. Drain
		// the request first and keep the conn open until the
		// client closes it: closing with unread request bytes
		// queued RSTs the connection and can discard the reply.
		conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
		br := bufio.NewReader(conn)
		for {
			line, err := br.ReadString('\n')
			if err != nil || line == "\r\n" {
				break
			}
		}
		io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
		io.Copy(io.Discard, br)
	}()

	cfg := Config{Mode: ModeManual, SOCKS5: "socks5://" + ln.Addr().String()}
	client := &http.Client{Transport: buildTransport(func() Config { return cfg }, true), Timeout: 10 * time.Second}
	resp, err := client.Get("http://upload.cloud.189.cn:443/")
	if err != nil {
		t.Fatalf("request via SOCKS5: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "ok" {
		t.Fatalf("body = %q, want ok", body)
	}
	select {
	case req := <-reqCh:
		if req.atyp != 0x03 || req.host != "upload.cloud.189.cn" || req.port != 443 {
			t.Fatalf("SOCKS5 request = %+v, want FQDN upload.cloud.189.cn:443", req)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fake SOCKS5 server saw no request")
	}
}

// TestTransportOrSharedForceIPv4Shape: zero config must not hand
// back the shared (unpinned) transport, and a per-mount config
// gets its own transport too. Zero config is a singleton so
// Configure can close its idle pool on a proxy switch.
func TestTransportOrSharedForceIPv4Shape(t *testing.T) {
	if TransportOrSharedForceIPv4(Config{}) == Transport() {
		t.Fatal("zero config must not return the shared unpinned transport")
	}
	if TransportOrSharedForceIPv4(Config{}) != TransportOrSharedForceIPv4(Config{}) {
		t.Fatal("zero config must return the shared IPv4-pinned transport")
	}
	manual := Config{Mode: ModeManual, HTTP: "http://127.0.0.1:7890"}
	if TransportOrSharedForceIPv4(manual) == Transport() {
		t.Fatal("manual config must not return the shared transport")
	}
}
