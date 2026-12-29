// SPDX-License-Identifier: MPL-2.0
package changefeed

import (
	"bytes"
	"context"
	"errors"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

type deltaMock struct {
	storage.Provider
	rounds [][]domain.Node
	i      int
}

func (m *deltaMock) Delta(_ context.Context, cursor string) ([]domain.Node, string, error) {
	if cursor == "" {
		return nil, "c1", nil
	}
	if m.i >= len(m.rounds) {
		return nil, cursor, nil
	}
	out := m.rounds[m.i]
	m.i++
	return out, "c-next", nil
}

func TestDiscovererRoundsAndConsumers(t *testing.T) {
	db, err := cache.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.SQL.Close() }()
	mock := &deltaMock{rounds: [][]domain.Node{
		{{Ref: "a.txt", StableID: "s1", Path: "/a.txt", Name: "a.txt", Size: 1}},
		{{Ref: "a.txt", StableID: "s1", Path: "/a.txt", Name: "a.txt",
			Extra: map[string]string{"removed": "true"}}},
	}}
	feed := New(db, func(string) (storage.Provider, error) { return mock, nil }, nil)
	ctx := context.Background()
	// Baseline round: no entries.
	if err := feed.RoundOnce(ctx, "mnt-1"); err != nil {
		t.Fatal(err)
	}
	if tail, _ := db.ChangeLogTail("mnt-1"); tail != 0 {
		t.Fatalf("baseline wrote %d entries", tail)
	}
	if err := feed.RoundOnce(ctx, "mnt-1"); err != nil {
		t.Fatal(err)
	}
	if err := feed.RoundOnce(ctx, "mnt-1"); err != nil {
		t.Fatal(err)
	}
	entries, tail, err := feed.Changes("mnt-1", 0, 10)
	if err != nil || len(entries) != 2 || tail != 2 {
		t.Fatalf("entries=%d tail=%d err=%v", len(entries), tail, err)
	}
	if entries[0].Kind != "upsert" || entries[1].Kind != "delete" {
		t.Fatalf("kinds: %s %s", entries[0].Kind, entries[1].Kind)
	}
	// Cursor persisted across Feed instances.
	cur, _ := db.FeedCursor("mnt-1")
	if cur != "c-next" {
		t.Fatalf("cursor = %q", cur)
	}
}

func TestAnchorExpired(t *testing.T) {
	db, err := cache.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.SQL.Close() }()
	feed := New(db, nil, nil)
	_, _ = db.AppendChanges("mnt-1", []cache.ChangeEntry{{Kind: "upsert", Ref: "a"}})
	_, _ = db.AppendChanges("mnt-1", []cache.ChangeEntry{{Kind: "upsert", Ref: "b"}})
	_, _ = db.SQL.Exec(`DELETE FROM change_log WHERE seq = 1`)
	if _, _, err := feed.Changes("mnt-1", 0, 10); err != ErrAnchorExpired {
		t.Fatalf("err = %v, want ErrAnchorExpired", err)
	}
}

func TestIntervalForPolicy(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cases := []struct {
		name       string
		lastActive time.Time
		backoff    time.Time
		want       time.Duration
	}{
		{"just active", now, time.Time{}, PollInterval},
		{"idle 10m still 30s", now.Add(-10 * time.Minute), time.Time{}, PollInterval},
		{"deep idle edge", now.Add(-DeepIdleAfter), time.Time{}, DeepIdleInterval},
		{"deep idle", now.Add(-2 * time.Hour), time.Time{}, DeepIdleInterval},
		{"backoff overrides", now, now.Add(90 * time.Second), 90 * time.Second},
		{"expired backoff ignored", now, now.Add(-time.Second), PollInterval},
	}
	for _, c := range cases {
		if got := intervalFor(now, c.lastActive, c.backoff); got != c.want {
			t.Errorf("%s: intervalFor = %s, want %s", c.name, got, c.want)
		}
	}
	if PollInterval != 30*time.Second {
		t.Errorf("PollInterval = %s, user policy is 30s", PollInterval)
	}
}

func TestBackoffFor(t *testing.T) {
	cases := []struct {
		streak int
		rate   bool
		want   time.Duration
	}{
		{1, false, 30 * time.Second},
		{2, false, 60 * time.Second},
		{3, false, 120 * time.Second},
		{10, false, BackoffMax},
		{1, true, 60 * time.Second},
		{2, true, 120 * time.Second},
		{10, true, BackoffMax},
	}
	for _, c := range cases {
		if got := backoffFor(c.streak, c.rate); got != c.want {
			t.Errorf("backoffFor(%d,%v) = %s, want %s", c.streak, c.rate, got, c.want)
		}
	}
	if !isRateLimited(errString("HTTP 429 Too Many Requests")) ||
		!isRateLimited(errString("quota exceeded (403)")) ||
		isRateLimited(errString("connection reset")) ||
		isRateLimited(nil) {
		t.Error("isRateLimited classification wrong")
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestTouchRecordsOnlyAndSignalRespectsBackoff(t *testing.T) {
	now := time.Now()
	w := &worker{kick: make(chan struct{}, 1), done: make(chan struct{}),
		lastActive: now.Add(-time.Hour), lastRound: now.Add(-time.Hour)}
	feed := &Feed{workers: map[string]*worker{"mnt-1": w}}

	// Touch records activity but never kicks a round —
	// only enumeration kicks, the rest waits for the poll.
	feed.Touch("mnt-1")
	if len(w.kick) != 0 {
		t.Fatal("touch kicked a round")
	}
	w.mu.Lock()
	if time.Since(w.lastActive) > time.Second {
		t.Fatal("touch did not record activity")
	}
	w.backoffUntil = time.Now().Add(2 * time.Minute)
	w.mu.Unlock()
	feed.Signal("mnt-1")
	if len(w.kick) != 0 {
		t.Fatal("signal during backoff: backoff must win")
	}
	if d := feed.nextDelay("mnt-1", w, time.Now()); d <= time.Minute || d > 2*time.Minute {
		t.Fatalf("nextDelay during backoff = %s, want ~2m", d)
	}
	// Backoff over, round just ran: next scheduled round is
	// one 30s poll interval out (plus phase stagger < 30s).
	w.mu.Lock()
	w.backoffUntil = time.Time{}
	w.lastRound = time.Now()
	w.mu.Unlock()
	if d := feed.nextDelay("mnt-1", w, time.Now()); d <= 0 || d > 2*PollInterval {
		t.Fatalf("nextDelay = %s, want (0,%s] incl. phase stagger", d, 2*PollInterval)
	}
}

func TestKickOnEnumerateCoalesceAndBackoff(t *testing.T) {
	now := time.Now()
	w := &worker{kick: make(chan struct{}, 1), done: make(chan struct{}),
		lastActive: now.Add(-time.Hour), lastRound: now} // round just ran
	feed := &Feed{workers: map[string]*worker{"mnt-1": w}}

	// Opening the folder kicks even though a round just
	// ran — enumeration is an explicit freshness check.
	feed.KickOnEnumerate("mnt-1")
	if len(w.kick) != 1 {
		t.Fatal("enumerate did not kick")
	}
	<-w.kick
	// Burst inside the coalesce window: no repeat kick.
	feed.KickOnEnumerate("mnt-1")
	feed.KickOnEnumerate("mnt-1")
	if len(w.kick) != 0 {
		t.Fatal("enumerate kick not coalesced")
	}
	// Window passed: kicks again.
	w.mu.Lock()
	w.lastEnumKick = time.Now().Add(-EnumKickCoalesce - time.Second)
	w.mu.Unlock()
	feed.KickOnEnumerate("mnt-1")
	if len(w.kick) != 1 {
		t.Fatal("enumerate after coalesce window did not kick")
	}
	<-w.kick
	// Backoff suppresses the kick (activity still recorded).
	w.mu.Lock()
	w.backoffUntil = time.Now().Add(time.Minute)
	w.lastEnumKick = time.Time{}
	w.lastActive = time.Now().Add(-time.Hour)
	w.mu.Unlock()
	feed.KickOnEnumerate("mnt-1")
	if len(w.kick) != 0 {
		t.Fatal("enumerate kicked during backoff")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if time.Since(w.lastActive) > time.Second {
		t.Fatal("enumerate did not record activity")
	}
}

func TestIsNotReady(t *testing.T) {
	if !isNotReady(errString(`app: unknown mount "mnt-1"`)) ||
		isNotReady(errString("HTTP 429")) || isNotReady(nil) {
		t.Error("isNotReady classification wrong")
	}
}

func TestStaggeredDelayPhases(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	interval := 20 * time.Second
	// Same last round, different phases -> different delays,
	// each at least the interval and less than two.
	seen := map[time.Duration]bool{}
	for _, id := range []string{"mnt-1", "mnt-2", "mnt-3", "mnt-4", "mnt-5", "mnt-6"} {
		d := staggeredDelay(base, base, interval, phaseFor(id))
		if d < interval || d >= 2*interval {
			t.Fatalf("%s delay = %s, want [%s,%s)", id, d, interval, 2*interval)
		}
		seen[d] = true
	}
	if len(seen) < 3 {
		t.Fatalf("phases barely differ: %v", seen)
	}
	// Deterministic per mount.
	if first, second := phaseFor("mnt-1"), phaseFor("mnt-1"); first != second {
		t.Fatal("phase not deterministic")
	}
	// A round that started on its phase grid repeats exactly
	// one interval later (no cumulative drift).
	phase := phaseFor("mnt-1")
	start := time.Unix(0, 0).Add(phase + 100*interval)
	if d := staggeredDelay(start, start, interval, phase); d != interval {
		t.Fatalf("aligned delay = %s, want %s", d, interval)
	}
}

type blockingDelta struct {
	storage.Provider
	enter   chan struct{}
	release chan struct{}
}

func (m *blockingDelta) Delta(ctx context.Context, _ string) ([]domain.Node, string, error) {
	m.enter <- struct{}{}
	select {
	case <-m.release:
	case <-ctx.Done():
	}
	return nil, "c1", nil
}

func TestConcurrentRoundCap(t *testing.T) {
	db, err := cache.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.SQL.Close() }()
	mock := &blockingDelta{enter: make(chan struct{}, 8), release: make(chan struct{})}
	feed := New(db, func(string) (storage.Provider, error) { return mock, nil }, nil)
	for i := 0; i < 4; i++ {
		_ = db.SetFeedState(string(rune('a'+i))+"-mnt", "c0", "")
	}
	ctx := context.Background()
	done := make(chan struct{}, 4)
	for i := 0; i < 4; i++ {
		id := string(rune('a'+i)) + "-mnt"
		w := &worker{kick: make(chan struct{}, 1), done: make(chan struct{}),
			lastActive: time.Now(), phase: phaseFor(id)}
		feed.mu.Lock()
		feed.workers[id] = w
		feed.mu.Unlock()
		go func() { feed.round(ctx, id, w, false); done <- struct{}{} }()
	}
	// Exactly MaxConcurrentRounds enter Delta; the rest queue.
	for i := 0; i < MaxConcurrentRounds; i++ {
		select {
		case <-mock.enter:
		case <-time.After(5 * time.Second):
			t.Fatal("rounds did not start")
		}
	}
	select {
	case <-mock.enter:
		t.Fatal("more than MaxConcurrentRounds in flight")
	case <-time.After(300 * time.Millisecond):
	}
	close(mock.release)
	for i := 0; i < 4; i++ {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("queued rounds did not drain")
		}
	}
}

// pagerMock serves N pages with a per-page delay.
type pagerMock struct {
	storage.Provider
	pages int
	delay time.Duration
	page  int
}

func (m *pagerMock) Delta(ctx context.Context, cursor string) ([]domain.Node, string, error) {
	var out []domain.Node
	for {
		changes, next, done, err := m.DeltaPage(ctx, cursor)
		if err != nil {
			return nil, "", err
		}
		out = append(out, changes...)
		cursor = next
		if done {
			return out, cursor, nil
		}
	}
}

func (m *pagerMock) DeltaPage(ctx context.Context, cursor string) ([]domain.Node, string, bool, error) {
	if cursor == "" {
		return nil, "c0", true, nil
	}
	select {
	case <-time.After(m.delay):
	case <-ctx.Done():
		return nil, "", false, ctx.Err()
	}
	m.page++
	done := m.page >= m.pages
	return []domain.Node{{Ref: "f", StableID: "s", Path: "/f", Name: "f"}},
		"c-next", done, nil
}

func TestBigMountPagingDoesNotStarveSmall(t *testing.T) {
	oldSlice := YieldSlice
	YieldSlice = 60 * time.Millisecond
	defer func() { YieldSlice = oldSlice }()
	db, err := cache.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.SQL.Close() }()
	big := &pagerMock{pages: 40, delay: 20 * time.Millisecond} // ~800ms burst
	small := &pagerMock{pages: 1, delay: 5 * time.Millisecond}
	providers := map[string]storage.Provider{"big": big, "small": small}
	feed := New(db, func(id string) (storage.Provider, error) { return providers[id], nil }, nil)
	_ = db.SetFeedState("big", "c0", "")
	_ = db.SetFeedState("small", "c0", "")
	// Fill the other incremental slot with a blocker so the
	// big mount's yielding is what lets small in.
	blocker := &blockingDelta{enter: make(chan struct{}, 1), release: make(chan struct{})}
	providers["blocker"] = blocker
	_ = db.SetFeedState("blocker", "c0", "")
	mkWorker := func(id string) *worker {
		w := &worker{kick: make(chan struct{}, 1), done: make(chan struct{}),
			lastActive: time.Now(), phase: phaseFor(id)}
		feed.mu.Lock()
		feed.workers[id] = w
		feed.mu.Unlock()
		return w
	}
	ctx := context.Background()
	go feed.round(ctx, "blocker", mkWorker("blocker"), false)
	<-blocker.enter
	bigDone := make(chan struct{})
	go func() { feed.round(ctx, "big", mkWorker("big"), false); close(bigDone) }()
	time.Sleep(50 * time.Millisecond) // big is paging
	smallDone := make(chan struct{})
	go func() { feed.round(ctx, "small", mkWorker("small"), false); close(smallDone) }()
	select {
	case <-smallDone:
	case <-time.After(3 * time.Second):
		t.Fatal("small mount starved behind big mount paging")
	}
	select {
	case <-bigDone:
		t.Fatal("big finished before small: test did not exercise yielding")
	default:
	}
	close(blocker.release)
	select {
	case <-bigDone:
	case <-time.After(5 * time.Second):
		t.Fatal("big mount never finished")
	}
	if big.page != 40 {
		t.Fatalf("big pages = %d, want 40 (cursor resumed across yields)", big.page)
	}
}

func TestBaselineLaneDoesNotBlockIncremental(t *testing.T) {
	db, err := cache.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.SQL.Close() }()
	// Baseline mount blocks inside Delta (empty cursor);
	// incremental mounts must still run (separate lane).
	base := &blockingDelta{enter: make(chan struct{}, 1), release: make(chan struct{})}
	inc := &pagerMock{pages: 1, delay: time.Millisecond}
	providers := map[string]storage.Provider{"new-mnt": base, "inc-mnt": inc}
	feed := New(db, func(id string) (storage.Provider, error) { return providers[id], nil }, nil)
	_ = db.SetFeedState("inc-mnt", "c0", "")
	mkWorker := func(id string) *worker {
		w := &worker{kick: make(chan struct{}, 1), done: make(chan struct{}),
			lastActive: time.Now(), phase: phaseFor(id)}
		feed.mu.Lock()
		feed.workers[id] = w
		feed.mu.Unlock()
		return w
	}
	ctx := context.Background()
	baseDone := make(chan struct{})
	go func() { feed.round(ctx, "new-mnt", mkWorker("new-mnt"), false); close(baseDone) }()
	<-base.enter // baseline in flight, holding its lane
	incDone := make(chan struct{})
	go func() { feed.round(ctx, "inc-mnt", mkWorker("inc-mnt"), false); close(incDone) }()
	select {
	case <-incDone:
	case <-time.After(3 * time.Second):
		t.Fatal("incremental blocked behind baseline lane")
	}
	close(base.release)
	select {
	case <-baseDone:
	case <-time.After(3 * time.Second):
		t.Fatal("baseline never finished")
	}
}

func TestKickPriorityJumpsQueue(t *testing.T) {
	g := newGate(1)
	ctx := context.Background()
	held, _ := g.acquire(ctx, false)
	order := make(chan string, 2)
	go func() {
		l, _ := g.acquire(ctx, false)
		order <- "normal"
		l.release()
	}()
	time.Sleep(50 * time.Millisecond) // normal queued first
	go func() {
		l, _ := g.acquire(ctx, true)
		order <- "kick"
		l.release()
	}()
	time.Sleep(50 * time.Millisecond)
	held.release()
	if first := <-order; first != "kick" {
		t.Fatalf("first granted = %s, want kick (priority)", first)
	}
	if second := <-order; second != "normal" {
		t.Fatalf("second granted = %s, want normal", second)
	}
}

func TestPageTimeoutReleasesAndBacksOff(t *testing.T) {
	oldTimeout := PageTimeout
	PageTimeout = 80 * time.Millisecond
	defer func() { PageTimeout = oldTimeout }()
	db, err := cache.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.SQL.Close() }()
	slow := &pagerMock{pages: 5, delay: 10 * time.Second}
	feed := New(db, func(string) (storage.Provider, error) { return slow, nil }, nil)
	_ = db.SetFeedState("mnt-1", "c0", "")
	w := &worker{kick: make(chan struct{}, 1), done: make(chan struct{}),
		lastActive: time.Now(), phase: phaseFor("mnt-1")}
	feed.mu.Lock()
	feed.workers["mnt-1"] = w
	feed.mu.Unlock()
	start := time.Now()
	feed.round(context.Background(), "mnt-1", w, false)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("round took %s, page timeout did not fire", elapsed)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.errStreak != 1 || !w.backoffUntil.After(time.Now()) {
		t.Fatalf("timeout did not back off: streak=%d until=%v", w.errStreak, w.backoffUntil)
	}
	if feed.incGate.inFlight != 0 {
		t.Fatal("slot not released after timeout")
	}
}

func TestPollLogAndSummary(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	feed := &Feed{workers: map[string]*worker{},
		incGate: newGate(2), baseGate: newGate(1),
		NameFor: func(string) (string, string) { return "sp@sdyun", "onedrive" }}
	feed.record("mnt-1", "incremental", false, 3*time.Millisecond, 120*time.Millisecond,
		roundStats{pages: 1, changes: 0}, nil, 0)
	feed.record("mnt-1", "incremental", true, 6*time.Second, 200*time.Millisecond,
		roundStats{pages: 2, changes: 5}, nil, 0)
	feed.record("mnt-1", "baseline", false, 0, time.Second,
		roundStats{}, errString("HTTP 429"), time.Minute)
	out := buf.String()
	for _, want := range []string{
		`[fp-poll] level=debug mount="sp@sdyun" kind=onedrive lane=incremental kick=false`,
		`level=info`, `kick=true`, `changes=5`,
		`lane=baseline`, `result=error`, `backoff=1m0s`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q in:\n%s", want, out)
		}
	}
	buf.Reset()
	feed.stats().summarize()
	out = buf.String()
	for _, want := range []string{"[fp-poll-summary]", "mounts=1", "rounds=3",
		"changes=5", "errors=1", "inFlight=inc:0,base:0", "sp@sdyun:rounds=3"} {
		if !strings.Contains(out, want) {
			t.Errorf("summary missing %q in:\n%s", want, out)
		}
	}
}

// longpollMock is a DeltaSource + DeltaWaiter (Dropbox
// shape): WaitChanges blocks until the test releases it.
type longpollMock struct {
	storage.Provider
	mu       sync.Mutex
	rounds   int
	waitCh   chan bool
	waitErr  error
	waitSeen chan string
}

func (m *longpollMock) Delta(_ context.Context, cursor string) ([]domain.Node, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rounds++
	if cursor == "" {
		return nil, "c1", nil
	}
	return []domain.Node{{Ref: "a.txt", StableID: "s1", Path: "/a.txt",
		Name: "a.txt", Size: 1}}, "c2", nil
}

func (m *longpollMock) WaitChanges(ctx context.Context, cursor string, _ time.Duration) (bool, error) {
	select {
	case m.waitSeen <- cursor:
	default:
	}
	if m.waitErr != nil {
		return false, m.waitErr
	}
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case changed := <-m.waitCh:
		return changed, nil
	}
}

func (m *longpollMock) roundCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rounds
}

// TestLongpollWake (v0.73.0 P1): a DeltaWaiter mount holds
// the longpoll instead of the 30s timer; a change report
// rounds immediately, a no-change timeout re-waits without
// burning a delta round, and Stop interrupts the wait.
func TestLongpollWake(t *testing.T) {
	db, err := cache.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.SQL.Close() }()
	mock := &longpollMock{waitCh: make(chan bool, 4), waitSeen: make(chan string, 4)}
	feed := New(db, func(string) (storage.Provider, error) { return mock, nil }, nil)
	feed.Start("mnt-lp")
	defer feed.Stop("mnt-lp")

	// Baseline round, then the discoverer must be holding a
	// longpoll on the established cursor (not sleeping 30s).
	select {
	case cur := <-mock.waitSeen:
		if cur != "c1" {
			t.Fatalf("longpoll cursor = %q, want c1", cur)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("longpoll never started")
	}
	if got := mock.roundCount(); got != 1 {
		t.Fatalf("rounds before wake = %d, want 1 (baseline)", got)
	}
	// No-change timeout: re-wait, no delta round.
	mock.waitCh <- false
	select {
	case <-mock.waitSeen:
	case <-time.After(5 * time.Second):
		t.Fatal("longpoll did not re-wait after no-change")
	}
	if got := mock.roundCount(); got != 1 {
		t.Fatalf("no-change burned a round: rounds = %d", got)
	}
	// Change report: immediate round, entry lands.
	mock.waitCh <- true
	deadline := time.Now().Add(5 * time.Second)
	for mock.roundCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := mock.roundCount(); got != 2 {
		t.Fatalf("rounds after wake = %d, want 2", got)
	}
	if tail, _ := db.ChangeLogTail("mnt-lp"); tail != 1 {
		t.Fatalf("change log tail = %d, want 1", tail)
	}
}

// TestCursorInvalidRebaselines: a dead delta cursor
// (Dropbox reset) clears instead of backing off forever.
func TestCursorInvalidRebaselines(t *testing.T) {
	db, err := cache.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.SQL.Close() }()
	feed := New(db, nil, nil)
	_ = db.SetFeedState("mnt-1", "dead-cur", "")
	feed.noteRoundError("mnt-1", "dead-cur",
		errString("dropbox api 409: reset/"))
	if cur, _ := db.FeedCursor("mnt-1"); cur != "" {
		t.Fatalf("cursor = %q, want cleared for re-baseline", cur)
	}
	// Transient network reset must NOT clear the cursor.
	_ = db.SetFeedState("mnt-1", "good-cur", "")
	feed.noteRoundError("mnt-1", "good-cur",
		errString("connection reset by peer"))
	if cur, _ := db.FeedCursor("mnt-1"); cur != "good-cur" {
		t.Fatalf("cursor = %q, want kept", cur)
	}
	if !isCursorInvalid(errString("HTTP 410 Gone")) ||
		isCursorInvalid(errString("connection reset")) {
		t.Fatal("isCursorInvalid classification wrong")
	}
}

// Cursor death: cleared for re-baseline, OnCursorInvalid
// fires (directory-cache calibration), next round
// re-establishes the cursor — reconnect without a scan
// loop on a dead token.
type cursorDeathMock struct {
	storage.Provider
	calls int
}

func (m *cursorDeathMock) Delta(_ context.Context, cursor string) ([]domain.Node, string, error) {
	m.calls++
	if cursor == "dead" {
		return nil, "", errors.New("410 resyncRequired: delta token expired")
	}
	return nil, "fresh", nil
}

func TestCursorInvalidCalibratesAndRebaselines(t *testing.T) {
	db, err := cache.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.SQL.Close() }()
	_ = db.SetFeedState("mnt-1", "dead", "")
	mock := &cursorDeathMock{}
	feed := New(db, func(string) (storage.Provider, error) { return mock, nil }, nil)
	calibrated := ""
	feed.OnCursorInvalid = func(mountID string) { calibrated = mountID }
	if err := feed.RoundOnce(context.Background(), "mnt-1"); err == nil {
		t.Fatal("dead cursor round should error")
	}
	if calibrated != "mnt-1" {
		t.Fatalf("OnCursorInvalid not fired: %q", calibrated)
	}
	if cur, _ := db.FeedCursor("mnt-1"); cur != "" {
		t.Fatalf("cursor not cleared: %q", cur)
	}
	// Reconnect: next round re-baselines from empty.
	if err := feed.RoundOnce(context.Background(), "mnt-1"); err != nil {
		t.Fatal(err)
	}
	if cur, _ := db.FeedCursor("mnt-1"); cur != "fresh" {
		t.Fatalf("cursor not re-established: %q", cur)
	}
}
