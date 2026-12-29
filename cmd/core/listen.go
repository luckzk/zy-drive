// SPDX-License-Identifier: MPL-2.0
package main

import (
	"log"
	"net"
)

// preferredAddr is the core's stable loopback address. The shell
// loads the page from http://<addr>/, so the port is part of the
// web origin: with a random port (127.0.0.1:0) every launch was
// a different origin and localStorage — the first-screen cache
// (mount cards + quotas), group collapse, view/sort prefs —
// never survived a restart. Cards still appeared (SQLite mount
// summaries), but capacities were missing until the quota probes
// finished, every single launch. A stable port makes the origin
// stable; the per-launch random token still guards the API, and
// the bind stays loopback-only.
const preferredAddr = "127.0.0.1:18765"

// listenCore binds addr. When addr is the default (not explicitly
// passed) and the preferred port is taken — another app, a zombie
// core — it falls back to a random loopback port instead of
// failing to start: the app works, only that launch misses the
// first-screen cache. An explicitly passed --addr is honoured
// strictly (dev/tests get exactly what they asked for, or an
// error).
func listenCore(addr string, explicit bool) (net.Listener, error) {
	if explicit {
		return net.Listen("tcp", addr)
	}
	ln, err := net.Listen("tcp", preferredAddr)
	if err == nil {
		return ln, nil
	}
	log.Printf("core: preferred port %s unavailable (%v); falling back to a random loopback port (first-screen cache will miss this launch)", preferredAddr, err)
	return net.Listen("tcp", "127.0.0.1:0")
}
