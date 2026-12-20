// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"testing"

	"github.com/luckzk/zy-drive/internal/netproxy"
	"github.com/luckzk/zy-drive/internal/storage"
)

// TestClientsRideIPv4Transport: every cloud189 client (signed API,
// download, part PUT, login) must ride the IPv4-pinned transport
// (transport189), never the shared unpinned one — a client left
// on the shared transport would silently keep using the slow
// IPv6 route this pin exists to avoid.
func TestClientsRideIPv4Transport(t *testing.T) {
	cfg := storage.Config{}
	p := &Provider{login: NewLoginClient(cfg)}

	if got := p.login.http.HTTP.Transport; got == netproxy.Transport() {
		t.Fatal("login client rides the shared unpinned transport")
	}
	signed := newSignedClient(cfg, p)
	st, ok := signed.http.HTTP.Transport.(*signingTransport)
	if !ok {
		t.Fatalf("signed client transport = %T, want *signingTransport", signed.http.HTTP.Transport)
	}
	if st.base == netproxy.Transport() {
		t.Fatal("signed client base rides the shared unpinned transport")
	}
	dl := newDownloadClient(cfg)
	if dl.http.Transport == netproxy.Transport() || dl.probe.Transport == netproxy.Transport() {
		t.Fatal("download/probe client rides the shared unpinned transport")
	}
	if newPutClient(cfg).Transport == netproxy.Transport() {
		t.Fatal("part PUT client rides the shared unpinned transport")
	}
}
