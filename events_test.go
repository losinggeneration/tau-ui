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
	if got := open.take(); !slices.Equal(sorted(got), []string{eventConversation, eventInstances}) {
		t.Errorf("w1 page got %v", got)
	}
	if got := other.take(); !slices.Equal(got, []string{eventInstances}) {
		t.Errorf("w2 page got %v", got)
	}
	if got := list.take(); !slices.Equal(got, []string{eventInstances}) {
		t.Errorf("list page got %v", got)
	}
	if got := open.take(); len(got) != 0 {
		t.Errorf("second take got %v", got)
	}
	h.unsubscribe(open)
	h.publish(eventConversation, "w1") // must not block or panic
	var nilHub *eventHub
	nilHub.publish(eventInstances, "")
}

func sorted(s []string) []string { slices.Sort(s); return s }
