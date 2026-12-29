// SPDX-License-Identifier: MPL-2.0
package main

import (
	"net"
	"testing"
)

// The page origin must be stable across launches or localStorage
// (first-screen cache incl. quotas) resets every start.
func TestListenCorePrefersStablePort(t *testing.T) {
	ln, err := listenCore("127.0.0.1:0", false)
	if err != nil {
		t.Fatalf("listenCore: %v", err)
	}
	defer ln.Close()
	if got := ln.Addr().String(); got != preferredAddr {
		// Preferred port may be taken on the test machine; then
		// the fallback must still be loopback.
		host, _, err := net.SplitHostPort(got)
		if err != nil || host != "127.0.0.1" {
			t.Fatalf("fallback addr = %s, want loopback", got)
		}
		t.Skipf("preferred port %s taken on this machine, fell back to %s", preferredAddr, got)
	}
}

func TestListenCoreFallsBackWhenPreferredTaken(t *testing.T) {
	blocker, err := net.Listen("tcp", preferredAddr)
	if err != nil {
		t.Skipf("preferred port already taken: %v", err)
	}
	defer blocker.Close()
	ln, err := listenCore("127.0.0.1:0", false)
	if err != nil {
		t.Fatalf("listenCore fallback: %v", err)
	}
	defer ln.Close()
	if ln.Addr().String() == preferredAddr {
		t.Fatal("expected a different (random) port when preferred is taken")
	}
	host, _, err := net.SplitHostPort(ln.Addr().String())
	if err != nil || host != "127.0.0.1" {
		t.Fatalf("fallback addr = %s, want loopback", ln.Addr())
	}
}

func TestListenCoreExplicitAddrStrict(t *testing.T) {
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	if _, err := listenCore(blocker.Addr().String(), true); err == nil {
		t.Fatal("explicit addr in use must error, not silently fall back")
	}
	ln, err := listenCore("127.0.0.1:0", true)
	if err != nil {
		t.Fatalf("explicit random addr: %v", err)
	}
	ln.Close()
}
