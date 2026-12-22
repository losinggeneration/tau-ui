package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/losinggeneration/tau/rpc/coord"
)

// fakeSuggestions serves suggest_next_prompt from replies, one per call, and
// returns how many calls it took.
func fakeSuggestions(t *testing.T, replies ...string) (socket string, calls func() int) {
	t.Helper()
	dir, err := os.MkdirTemp("", "tau-ui-suggest-")
	if err != nil {
		t.Fatal(err)
	}
	socket = filepath.Join(dir, "c.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	served := 0
	var conns sync.WaitGroup
	conns.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				if !errors.Is(err, net.ErrClosed) {
					t.Error(err)
				}
				return
			}
			conns.Go(func() {
				link := coord.NewLink(conn)
				defer link.Close()
				hello, err := link.Read()
				if err != nil {
					return
				}
				if err := link.Send(coord.Frame{Type: coord.TypeWelcome, Version: coord.Version, Role: coord.RoleClient, ClientID: hello.ClientID}); err != nil {
					return
				}
				for {
					f, err := link.Read()
					if err != nil {
						return
					}
					var cmd struct{ Type string }
					if f.Type != coord.TypeCommand || json.Unmarshal(f.Command, &cmd) != nil || cmd.Type != "suggest_next_prompt" || f.InstanceID != "worker" {
						t.Errorf("unexpected frame: %+v %s", f, f.Command)
						return
					}
					mu.Lock()
					reply := replies[min(served, len(replies)-1)]
					served++
					mu.Unlock()
					if err := link.Send(coord.Frame{Type: coord.TypeResponse, ID: f.ID, InstanceID: f.InstanceID, Result: json.RawMessage(reply)}); err != nil {
						return
					}
				}
			})
		}
	})
	t.Cleanup(func() {
		ln.Close()
		conns.Wait()
		os.RemoveAll(dir)
	})
	return socket, func() int { mu.Lock(); defer mu.Unlock(); return served }
}

func getSuggestion(a app, query string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/worker/worker/suggest?"+query, nil)
	r.SetPathValue("id", "worker")
	w := httptest.NewRecorder()
	a.suggest(w, r)
	return w
}

func TestSuggest(t *testing.T) {
	suggestRetryDelay = 0
	const (
		text = `{"type":"response","ok":true,"result":{"text":"run the tests"}}`
		busy = `{"type":"response","ok":false,"error":{"code":"busy","message":"session already processing"}}`
	)
	tests := []struct {
		name      string
		off       bool
		replies   []string
		want      string
		wantCode  int
		wantCalls int
	}{
		{name: "off asks nothing", off: true, replies: []string{text}, want: "", wantCalls: 0},
		{name: "suggestion", replies: []string{text}, want: "run the tests", wantCalls: 1},
		{name: "busy retries once", replies: []string{busy, text}, want: "run the tests", wantCalls: 2},
		{name: "still busy shows nothing", replies: []string{busy}, want: "", wantCalls: 2},
		{name: "unsupported session", replies: []string{`{"type":"response","ok":false,"error":{"code":"not_supported","message":"this session can't suggest prompts"}}`}, want: "", wantCalls: 1},
		{name: "older worker", replies: []string{`{"type":"response","ok":false,"error":{"code":"unknown_command","message":"unknown command type: suggest_next_prompt"}}`}, want: "", wantCalls: 1},
		{name: "failure", replies: []string{`{"type":"response","ok":false,"error":{"code":"error","message":"model went away"}}`}, wantCode: http.StatusBadGateway, wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			socket, calls := fakeSuggestions(t, tt.replies...)
			a := app{socket: socket}
			if !tt.off {
				a.suggestions = &suggestCache{}
			}
			w := getSuggestion(a, "session=s&entry=e1")
			wantCode := cmp.Or(tt.wantCode, http.StatusOK)
			if w.Code != wantCode || (wantCode == http.StatusOK && w.Body.String() != tt.want) {
				t.Errorf("got %d %q, want %d %q", w.Code, w.Body.String(), wantCode, tt.want)
			}
			if calls() != tt.wantCalls {
				t.Errorf("calls = %d, want %d", calls(), tt.wantCalls)
			}
		})
	}
}

func TestSuggestCachesBySessionAndEntry(t *testing.T) {
	socket, calls := fakeSuggestions(t, `{"type":"response","ok":true,"result":{"text":"run the tests"}}`)
	a := app{socket: socket, suggestions: &suggestCache{}}
	for _, step := range []struct {
		query string
		calls int
	}{
		{"session=s&entry=e1", 1},
		{"session=s&entry=e1", 1}, // a reload or a second device
		{"session=s&entry=e2", 2}, // the conversation moved on
		{"session=other&entry=e2", 3},
	} {
		if w := getSuggestion(a, step.query); w.Body.String() != "run the tests" {
			t.Fatalf("%s: %d %q", step.query, w.Code, w.Body.String())
		}
		if calls() != step.calls {
			t.Errorf("%s: calls = %d, want %d", step.query, calls(), step.calls)
		}
	}
}
