// SPDX-License-Identifier: MPL-2.0
package app

import "sync"

// EventType classifies progress events pushed to the UI.
type EventType string

const (
	EventBrowseRefreshed  EventType = "browse.refreshed"
	EventBrowseError      EventType = "browse.error"
	EventTransferProgress EventType = "transfer.progress"
	EventJobDone          EventType = "job.done"
	EventJobFailed        EventType = "job.failed"
	// Async "用其他应用打开" / "在 Finder 中显示" (preview_open.go):
	// the RPC returns at once, the download runs in the
	// background, and these events carry the human sentence for
	// the Toast. JobID is the dedupe key (action+mount+ref) so
	// the frontend can update one Toast per file instead of
	// stacking progress lines.
	EventSystemOpenProgress EventType = "system-open.progress"
	EventSystemOpenDone     EventType = "system-open.done"
	EventSystemOpenFailed   EventType = "system-open.failed"
	// Gallery source scans (gallery.go): background index
	// builds report progress/done/failed the same way, JobID
	// "gallery:<sourceID>" so one Toast tracks one source.
	EventGalleryScanProgress EventType = "gallery.scan-progress"
	EventGalleryScanDone     EventType = "gallery.scan-done"
	EventGalleryScanFailed   EventType = "gallery.scan-failed"
)

// Event is one UI-facing progress notification. It carries no secrets.
type Event struct {
	Type    EventType `json:"type"`
	MountID string    `json:"mountId,omitempty"`
	// Ref is the directory the browse event is about (the ref Browse
	// was called with; "" is the mount root). The frontend only
	// reloads when it matches the directory on screen, so a refresh
	// for another folder never disturbs the current view.
	Ref     string `json:"ref,omitempty"`
	JobID   string `json:"jobId,omitempty"`
	Message string `json:"message,omitempty"`
}

// EventBus is a tiny in-process pub/sub for UI progress. The frontend
// subscribes via the shell bridge events (desktop) or SSE
// (Agent); the bus itself knows nothing about transports.
type EventBus struct {
	mu   sync.RWMutex
	subs map[chan Event]struct{}
}

// NewEventBus returns an empty bus.
func NewEventBus() *EventBus { return &EventBus{subs: map[chan Event]struct{}{}} }

// Subscribe returns a channel receiving events. Callers must call
// Unsubscribe when done.
func (b *EventBus) Subscribe() chan Event {
	ch := make(chan Event, 64)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	return ch
}

// Unsubscribe removes a subscription.
func (b *EventBus) Unsubscribe(ch chan Event) {
	b.mu.Lock()
	delete(b.subs, ch)
	b.mu.Unlock()
}

// Publish sends e to all subscribers, dropping it for slow subscribers
// rather than blocking the engine.
func (b *EventBus) Publish(e Event) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for ch := range b.subs {
		select {
		case ch <- e:
		default:
		}
	}
}

// MenuActionPayload is the zydrive:menu-action event payload:
// the shell routes a menu-bar shortcut to a page and the
// frontend switches on Action ("search" / "gallery" /
// "recents" / "shares" / "imagehost-records" / "settings" /
// ...). MountID rides along on "reauth", JobID on "sync-job";
// the rest are bare page/overlay requests. The contract is
// mirrored in frontend/src/lib/menuAction.ts — do not rename
// fields.
type MenuActionPayload struct {
	Action  string `json:"action"`
	MountID string `json:"mountId,omitempty"`
	JobID   string `json:"jobId,omitempty"`
}
