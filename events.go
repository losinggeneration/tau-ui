package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const (
	// Each stream event becomes the DOM event of the same name in the page,
	// which is what the instance list and the conversation refetch on.
	eventInstances    = "instanceListRefresh"
	eventConversation = "conversationRefresh"
	// eventNotice carries a plugin notification as JSON {text, error}. Unlike
	// the refresh events, each one is sent, since it's shown once and gone.
	eventNotice = "pluginNotice"
	// eventStopped says an instance stopped working, as JSON {id, name, status}.
	// Only /events carries it, which is where a page listens to notify.
	eventStopped = "instanceStopped"

	// eventGap bounds how often one page refetches. Streaming output sends an
	// event per chunk, and each event only means "refetch".
	eventGap = 250 * time.Millisecond
	// eventPing keeps proxies from closing a quiet stream.
	eventPing = 20 * time.Second
)

// eventHub tells open pages that something changed so they refetch. Events
// carry no data, so a page that falls behind only needs the latest of each.
type eventHub struct {
	mu   sync.Mutex
	subs map[*eventSub]struct{}
}

type eventSub struct {
	worker  string
	mu      sync.Mutex
	pending map[string]bool
	notices []streamNotice
	wake    chan struct{}
}

// streamNotice is an event with JSON data, sent once.
type streamNotice struct{ event, data string }

func newEventHub() *eventHub { return &eventHub{subs: make(map[*eventSub]struct{})} }

// publish sends name to every page, or only to pages showing worker.
func (h *eventHub) publish(name, worker string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		if worker != "" && s.worker != worker {
			continue
		}
		s.mu.Lock()
		s.pending[name] = true
		s.mu.Unlock()
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}

// notice sends a plugin notification to pages showing worker. A page that
// isn't open misses it, as a terminal that isn't attached would.
func (h *eventHub) notice(worker, text string, failed bool) {
	if worker == "" || text == "" {
		return
	}
	h.send(eventNotice, worker, map[string]any{"text": text, "error": failed})
}

// send queues an event for the streams opened for worker. An empty worker
// means the streams with no conversation open.
func (h *eventHub) send(event, worker string, v any) {
	if h == nil {
		return
	}
	data, _ := json.Marshal(v)
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		if s.worker != worker {
			continue
		}
		s.mu.Lock()
		// ponytail: drops the oldest past 20, a page that stalls that long has lost them anyway.
		s.notices = append(s.notices, streamNotice{event, string(data)})
		if len(s.notices) > 20 {
			s.notices = s.notices[len(s.notices)-20:]
		}
		s.mu.Unlock()
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}

func (h *eventHub) subscribe(worker string) *eventSub {
	s := &eventSub{worker: worker, pending: make(map[string]bool), wake: make(chan struct{}, 1)}
	h.mu.Lock()
	h.subs[s] = struct{}{}
	h.mu.Unlock()
	return s
}

func (h *eventHub) unsubscribe(s *eventSub) {
	h.mu.Lock()
	delete(h.subs, s)
	h.mu.Unlock()
}

func (s *eventSub) take() (names []string, notices []streamNotice) {
	s.mu.Lock()
	defer s.mu.Unlock()
	names = make([]string, 0, len(s.pending))
	for name := range s.pending {
		names = append(names, name)
	}
	clear(s.pending)
	notices, s.notices = s.notices, nil
	return names, notices
}

func (a app) events(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	// The stream outlives any server write timeout.
	_ = rc.SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	worker := r.PathValue("id") // Empty for a page with no conversation open.
	s := a.hub.subscribe(worker)
	defer a.hub.unsubscribe(s)
	send := func(name string) { _, _ = fmt.Fprintf(w, "event: %s\ndata:\n\n", name) }
	// A page that has just connected, or reconnected, may have missed
	// changes, so it starts by refetching.
	send(eventInstances)
	send(eventConversation)
	if err := rc.Flush(); err != nil {
		return
	}
	// Tau only sends a worker's events to attached clients, so keep the
	// restart watcher attached while this page is open.
	view := func() {
		if worker != "" && a.restarts != nil {
			a.restarts.view(worker)
		}
	}
	view()
	ping := time.NewTicker(eventPing)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			view()
			_, _ = fmt.Fprint(w, ": ping\n\n")
		case <-s.wake:
			names, notices := s.take()
			for _, name := range names {
				send(name)
			}
			for _, n := range notices {
				_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", n.event, n.data)
			}
		}
		if err := rc.Flush(); err != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(eventGap):
		}
	}
}
