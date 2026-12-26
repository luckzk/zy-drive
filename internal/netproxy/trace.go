// SPDX-License-Identifier: MPL-2.0
package netproxy

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http/httptrace"
	"sync"
	"time"
)

// TraceContext returns a context carrying an httptrace that
// records DNS/connect/TLS timings, plus a summary func for
// [ext-play] diagnostics. Reused connections report reused=true
// and zero connect times — that itself is the signal.
func TraceContext(ctx context.Context) (context.Context, func() string) {
	var mu sync.Mutex
	var dnsStart, connectStart, tlsStart time.Time
	var dns, connect, tlsDur time.Duration
	reused := false
	tr := &httptrace.ClientTrace{
		DNSStart:          func(httptrace.DNSStartInfo) { mu.Lock(); dnsStart = time.Now(); mu.Unlock() },
		DNSDone:           func(httptrace.DNSDoneInfo) { mu.Lock(); dns = time.Since(dnsStart); mu.Unlock() },
		ConnectStart:      func(_, _ string) { mu.Lock(); connectStart = time.Now(); mu.Unlock() },
		ConnectDone:       func(_, _ string, _ error) { mu.Lock(); connect = time.Since(connectStart); mu.Unlock() },
		TLSHandshakeStart: func() { mu.Lock(); tlsStart = time.Now(); mu.Unlock() },
		TLSHandshakeDone: func(_ tls.ConnectionState, _ error) {
			mu.Lock()
			tlsDur = time.Since(tlsStart)
			mu.Unlock()
		},
		GotConn: func(info httptrace.GotConnInfo) {
			mu.Lock()
			reused = info.Reused
			mu.Unlock()
		},
	}
	return httptrace.WithClientTrace(ctx, tr), func() string {
		mu.Lock()
		defer mu.Unlock()
		return fmt.Sprintf("reused=%v dns=%s connect=%s tls=%s", reused,
			dns.Round(time.Millisecond), connect.Round(time.Millisecond), tlsDur.Round(time.Millisecond))
	}
}
