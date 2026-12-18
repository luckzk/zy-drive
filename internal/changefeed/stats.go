// SPDX-License-Identifier: MPL-2.0
package changefeed

import (
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"
)

// Poll logging (2026-12-18, user testing 10 mounts):
// one structured line per round with prefix [fp-poll],
// plus a [fp-poll-summary] line every SummaryInterval.
// Empty fast rounds are level=debug (grep them out);
// changes, slow rounds (>5s), long queues and errors /
// backoff are level=info. Lines go through the standard
// logger, which the desktop points at
// ~/.config/zy-drive/logs/desktop.log.
var SummaryInterval = 5 * time.Minute

type roundStats struct {
	pages   int
	changes int
}

type mountStats struct {
	rounds   int
	empty    int
	errors   int
	changes  int
	totalDur time.Duration
	maxQueue time.Duration
}

type statsBook struct {
	mu     sync.Mutex
	byID   map[string]*mountStats
	once   sync.Once
	feed   *Feed
	window time.Time
}

func (f *Feed) stats() *statsBook {
	f.statsOnce.Do(func() {
		f.statsBook = &statsBook{byID: map[string]*mountStats{},
			feed: f, window: time.Now()}
	})
	return f.statsBook
}

// startSummary launches the periodic summary goroutine
// (once per Feed; lives for the desktop process).
func (f *Feed) startSummary() {
	b := f.stats()
	b.once.Do(func() {
		go func() {
			ticker := time.NewTicker(SummaryInterval)
			defer ticker.Stop()
			for range ticker.C {
				b.summarize()
			}
		}()
	})
}

func (f *Feed) mountLabel(mountID string) (name, kind string) {
	if f.NameFor != nil {
		if n, k := f.NameFor(mountID); n != "" {
			return n, k
		}
	}
	return mountID, "unknown"
}

// record logs one finished round and folds it into the
// summary window.
func (f *Feed) record(mountID, lane string, kick bool,
	queue, dur time.Duration, st roundStats, err error, backoff time.Duration) {
	name, kind := f.mountLabel(mountID)
	level := "debug"
	result := "ok"
	if err != nil {
		level, result = "info", "error"
		if isNotReady(err) {
			level = "debug" // mount still loading; retries every 5s
		}
	} else if st.changes > 0 || dur > 5*time.Second || queue > 5*time.Second {
		level = "info"
	}
	line := fmt.Sprintf("[fp-poll] level=%s mount=%q kind=%s lane=%s kick=%v queue=%s dur=%s pages=%d changes=%d result=%s",
		level, name, kind, lane, kick,
		queue.Round(time.Millisecond), dur.Round(time.Millisecond),
		st.pages, st.changes, result)
	if err != nil {
		line += fmt.Sprintf(" backoff=%s err=%q", backoff.Round(time.Second), err.Error())
	}
	log.Print(line)

	b := f.stats()
	b.mu.Lock()
	ms := b.byID[mountID]
	if ms == nil {
		ms = &mountStats{}
		b.byID[mountID] = ms
	}
	ms.rounds++
	ms.changes += st.changes
	ms.totalDur += dur
	if queue > ms.maxQueue {
		ms.maxQueue = queue
	}
	if err != nil {
		ms.errors++
	} else if st.changes == 0 {
		ms.empty++
	}
	b.mu.Unlock()
}

// summarize logs one [fp-poll-summary] line for the window
// and resets counters.
func (b *statsBook) summarize() {
	b.mu.Lock()
	byID := b.byID
	b.byID = map[string]*mountStats{}
	window := time.Since(b.window)
	b.window = time.Now()
	b.mu.Unlock()
	if len(byID) == 0 {
		return
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var totalRounds, totalChanges, totalErrors int
	var maxQueue time.Duration
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		ms := byID[id]
		name, _ := b.feed.mountLabel(id)
		avg := time.Duration(0)
		if ms.rounds > 0 {
			avg = ms.totalDur / time.Duration(ms.rounds)
		}
		parts = append(parts, fmt.Sprintf("%s:rounds=%d avg=%s maxq=%s chg=%d err=%d",
			name, ms.rounds, avg.Round(time.Millisecond),
			ms.maxQueue.Round(time.Millisecond), ms.changes, ms.errors))
		totalRounds += ms.rounds
		totalChanges += ms.changes
		totalErrors += ms.errors
		if ms.maxQueue > maxQueue {
			maxQueue = ms.maxQueue
		}
	}
	incInFlight, baseInFlight := 0, 0
	if b.feed.incGate != nil {
		b.feed.incGate.mu.Lock()
		incInFlight = b.feed.incGate.inFlight
		b.feed.incGate.mu.Unlock()
	}
	if b.feed.baseGate != nil {
		b.feed.baseGate.mu.Lock()
		baseInFlight = b.feed.baseGate.inFlight
		b.feed.baseGate.mu.Unlock()
	}
	log.Printf("[fp-poll-summary] window=%s mounts=%d rounds=%d changes=%d errors=%d maxQueue=%s inFlight=inc:%d,base:%d | %s",
		window.Round(time.Second), len(ids), totalRounds, totalChanges,
		totalErrors, maxQueue.Round(time.Millisecond),
		incInFlight, baseInFlight, strings.Join(parts, " "))
}
