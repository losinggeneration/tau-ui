package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// A page refetches as soon as its stream opens, so one that reconnects
// catches up on whatever changed while it was away.
func TestEventStreamStartsWithACatchUp(t *testing.T) {
	a := app{hub: newEventHub()}
	ctx, cancel := context.WithCancel(t.Context())
	r := httptest.NewRequest(http.MethodGet, "/worker/w1/events", nil).WithContext(ctx)
	r.SetPathValue("id", "w1")
	w := httptest.NewRecorder()
	cancel() // The handler writes the catch-up, then sees the page has gone.
	a.events(w, r)
	const want = "event: instanceListRefresh\ndata:\n\nevent: conversationRefresh\ndata:\n\n"
	if got := w.Body.String(); got != want || w.Header().Get("Content-Type") != "text/event-stream" {
		t.Errorf("stream opened with %q as %q", got, w.Header().Get("Content-Type"))
	}
}

func TestEventHubCoalescesAndScopes(t *testing.T) {
	h := newEventHub()
	open, other, list := h.subscribe("w1"), h.subscribe("w2"), h.subscribe("")
	for range 3 {
		h.publish(eventConversation, "w1")
	}
	h.publish(eventInstances, "")
	if got, _ := open.take(); !slices.Equal(sorted(got), []string{eventConversation, eventInstances}) {
		t.Errorf("w1 page got %v", got)
	}
	if got, _ := other.take(); !slices.Equal(got, []string{eventInstances}) {
		t.Errorf("w2 page got %v", got)
	}
	if got, _ := list.take(); !slices.Equal(got, []string{eventInstances}) {
		t.Errorf("list page got %v", got)
	}
	if got, _ := open.take(); len(got) != 0 {
		t.Errorf("second take got %v", got)
	}
	h.unsubscribe(open)
	h.publish(eventConversation, "w1") // must not block or panic
	var nilHub *eventHub
	nilHub.publish(eventInstances, "")
}

func sorted(s []string) []string { slices.Sort(s); return s }

// Plugin notices go only to pages showing their worker, each one once.
func TestEventHubNoticesAreScopedAndKept(t *testing.T) {
	h := newEventHub()
	open, other := h.subscribe("w1"), h.subscribe("w2")
	h.notice("w1", "Mode set.", false)
	h.notice("w1", "Unknown mode.", true)
	want := []streamNotice{{eventNotice, `{"error":false,"text":"Mode set."}`}, {eventNotice, `{"error":true,"text":"Unknown mode."}`}}
	if _, got := open.take(); !slices.Equal(got, want) {
		t.Errorf("w1 page got %v", got)
	}
	if _, got := other.take(); len(got) != 0 {
		t.Errorf("w2 page got %v", got)
	}
	if _, got := open.take(); len(got) != 0 {
		t.Errorf("second take got %v", got)
	}
}

// Plugins color their status for a terminal; the page shows the text alone.
func TestPlainDropsTerminalCodes(t *testing.T) {
	in := "○ 🐴 \x1b[38;2;128;128;128mponytail: \x1b[39m\x1b[1mULTRA\x1b[0m \x1b]8;;https://x\x07link\x1b]8;;\x1b\\ "
	if got, want := plain(in), "○ 🐴 ponytail: ULTRA link"; got != want {
		t.Errorf("plain = %q, want %q", got, want)
	}
}
