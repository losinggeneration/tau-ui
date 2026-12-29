package main

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/losinggeneration/tau/rpc/coord"
)

// Resuming a saved session from the History tab switches this worker to it,
// unless another worker already runs it or Tau says it belongs elsewhere.
func TestResumeSession(t *testing.T) {
	worker := coord.Instance{ID: "worker", CWD: "/work/repo", SessionID: "session", LinkState: coord.LinkConnected}
	holder := coord.Instance{ID: "holder", CWD: "/work/other", SessionID: "held", LinkState: coord.LinkConnected}
	exited := coord.Instance{ID: "gone", CWD: "/work/repo", SessionID: "saved", LinkState: coord.LinkExited}
	for _, test := range []struct {
		name, ref, session string
		otherProject       bool
		redirect, refused  string
		resumes            []string
		launched           string
	}{
		{name: "held by another worker", ref: "held", session: "session", redirect: "/worker/holder"},
		{name: "saved in this project", ref: "saved", session: "session", redirect: "/worker/worker", resumes: []string{"saved session"}},
		{name: "Tau says another project", ref: "saved", session: "session", otherProject: true, redirect: "/worker/replacement", resumes: []string{"saved session"}, launched: "/work/saved"},
		{name: "switched sessions", ref: "saved", session: "old", refused: sessionSwitched, resumes: []string{"saved old"}},
		{name: "not saved on the Tau host", ref: "missing", session: "session", refused: "session &#34;missing&#34; not found"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := &nameCoordinator{
				inst: worker, others: []coord.Instance{holder, exited},
				projects:     map[string]string{"held": "/work/other", "saved": "/work/saved"},
				otherProject: test.otherProject,
			}
			form := url.Values{"action": {"resume"}, "value": {test.ref}, "session": {test.session}, "tab": {"sessions"}}
			w := serveFake(t, fake)(http.MethodPost, "/worker/worker/controls", form)
			if got := w.Header().Get("HX-Redirect"); got != test.redirect {
				t.Errorf("redirect = %q, want %q: %s", got, test.redirect, w.Body)
			}
			if test.refused != "" && !strings.Contains(w.Body.String(), test.refused) {
				t.Errorf("refusal = %s, want %q", w.Body, test.refused)
			}
			fake.mu.Lock()
			defer fake.mu.Unlock()
			if !slices.Equal(fake.resumes, test.resumes) {
				t.Errorf("resume_session calls = %q, want %q", fake.resumes, test.resumes)
			}
			var launched string
			if fake.launched != nil {
				launched = fake.launched.CWD
			}
			if launched != test.launched {
				t.Errorf("launched in %q, want %q", launched, test.launched)
			}
		})
	}
}

// The Tau host can't locate a session saved on another node, so a worker
// there resumes one by the ID the History list gave.
func TestResumeSessionSavedOnTheInstancesNode(t *testing.T) {
	const saved = "019f3c8a-7c2d-7b1e-9a3f-2d4c6e8a0b1c"
	fake := &nameCoordinator{
		inst:     coord.Instance{ID: "worker", CWD: "/work/repo", Node: "pi", SessionID: "session", LinkState: coord.LinkConnected},
		projects: map[string]string{},
	}
	form := url.Values{"action": {"resume"}, "value": {saved}, "session": {"session"}, "tab": {"sessions"}}
	w := serveFake(t, fake)(http.MethodPost, "/worker/worker/controls", form)
	if got := w.Header().Get("HX-Redirect"); got != "/worker/worker" {
		t.Errorf("redirect = %q, want this worker: %s", got, w.Body)
	}
	if strings.Contains(w.Body.String(), "not found") {
		t.Errorf("asked the Tau host for a session saved on pi: %s", w.Body)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if !slices.Equal(fake.resumes, []string{saved + " session"}) {
		t.Errorf("resume_session calls = %q, want %q", fake.resumes, saved+" session")
	}
}
