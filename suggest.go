package main

import (
	"context"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/losinggeneration/tau/rpc/client"
)

// suggestRetryDelay gives a worker that just finished a run time to settle
// before a busy suggestion is asked again.
var suggestRetryDelay = time.Second

// suggestCache keeps each worker's last suggestion with the session and entry
// it follows, so a reload or a second device doesn't pay for another one.
type suggestCache struct {
	mu   sync.Mutex
	last map[string]cachedSuggestion // by worker
}

type cachedSuggestion struct{ key, text string }

func (c *suggestCache) get(worker, key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	last, ok := c.last[worker]
	return last.text, ok && last.key == key
}

func (c *suggestCache) put(worker, key, text string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.last == nil {
		c.last = map[string]cachedSuggestion{}
	}
	c.last[worker] = cachedSuggestion{key, text}
}

// suggest returns the worker's guess at the user's next prompt as plain
// text, or nothing. The browser only asks while the instance is idle, keyed
// by the session and the last entry it shows.
func (a app) suggest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if a.suggestions == nil {
		return
	}
	id := r.PathValue("id")
	key := r.URL.Query().Get("session") + "\n" + r.URL.Query().Get("entry")
	if text, ok := a.suggestions.get(id, key); ok {
		writeSuggestion(w, text)
		return
	}
	var out struct {
		Text string `json:"text"`
	}
	err := a.rpc(r, 40*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		err := call(ctx, c, id, "suggest_next_prompt", nil, &out)
		if !hasTauCode(err, "busy") {
			return err
		}
		select {
		case <-time.After(suggestRetryDelay):
		case <-ctx.Done():
			return ctx.Err()
		}
		return call(ctx, c, id, "suggest_next_prompt", nil, &out)
	})
	switch {
	case err == nil:
		a.suggestions.put(id, key, out.Text)
	case hasTauCode(err, "busy") || hasTauCode(err, "not_supported") || unsupported(err):
		// Nothing to show, and nothing worth reporting.
	default:
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeSuggestion(w, out.Text)
}

func writeSuggestion(w http.ResponseWriter, text string) {
	if _, err := w.Write([]byte(text)); err != nil {
		log.Printf("send suggestion: %v", err)
	}
}
