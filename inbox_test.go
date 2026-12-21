package main

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/losinggeneration/tau/rpc/coord"
)

func TestInstanceGroups(t *testing.T) {
	reset := time.Date(2026, 11, 24, 14, 0, 0, 0, time.Local)
	limit := coord.StateDetail{Provider: "codex", ResetsAt: reset}
	for _, test := range []struct {
		name, group, label string
		item               coord.Instance
		dismissed          bool
	}{
		{name: "error", group: "attention", label: "error: boom", item: coord.Instance{State: coord.StateError, StateDetail: coord.StateDetail{Message: "boom"}}},
		{name: "usage limit", group: "attention", label: "usage limit: codex, resets Tue Nov 24 14:00", item: coord.Instance{State: coord.StateUsageLimited, StateDetail: limit}},
		{name: "dismissed usage limit", group: "waiting", label: "usage limit: codex, resets Tue Nov 24 14:00", item: coord.Instance{State: coord.StateUsageLimited, StateDetail: limit}, dismissed: true},
		{name: "deferred", group: "waiting", label: "awaiting user", item: coord.Instance{State: coord.StateAwaitingUser}, dismissed: true},
		{name: "retired ready", group: "attention", label: "unknown: ready", item: coord.Instance{State: "ready"}},
		{name: "retired busy", group: "attention", label: "unknown: busy", item: coord.Instance{State: "busy"}},
		{name: "missing state", group: "attention", label: "unknown"},
		{name: "awaiting user", group: "input", label: "awaiting user", item: coord.Instance{State: coord.StateAwaitingUser}},
		{name: "needs input", group: "input", label: "needs input", item: coord.Instance{State: coord.StateNeedsInput}},
		{name: "pending dialogs", group: "input", label: "needs input (2)", item: coord.Instance{State: coord.StateWorking, PendingInputs: 2}},
		{name: "working", group: "working", label: "working", item: coord.Instance{State: coord.StateWorking}},
		{name: "plugin owes a turn", group: "working", label: "working: 2 subagents", item: coord.Instance{State: coord.StateWorking, StateDetail: coord.StateDetail{Message: "2 subagents"}}},
		{name: "retrying", group: "working", label: "retrying (2/5)", item: coord.Instance{State: coord.StateRetrying, StateDetail: coord.StateDetail{Attempt: 2, MaxAttempts: 5}}},
		{name: "paused", group: "waiting", label: "paused: codex", item: coord.Instance{State: coord.StatePaused, StateDetail: coord.StateDetail{Target: "codex"}}},
		{name: "disconnected", group: "disconnected", label: "disconnected", item: coord.Instance{State: coord.StateError, LinkState: coord.LinkDisconnected}},
		{name: "exited", group: "done", label: "exited", item: coord.Instance{State: "busy", LinkState: coord.LinkExited}},
	} {
		t.Run(test.name, func(t *testing.T) {
			card := summary(test.item)
			card.Dismissed = test.dismissed
			groups := groupInstances([]instance{card})
			if len(groups) != 1 || groups[0].Key != test.group || card.Label != test.label {
				t.Fatalf("got groups %+v, label %q; want group %q, label %q", groups, card.Label, test.group, test.label)
			}
		})
	}
}

func TestDismissedLimitHoldsForTheRun(t *testing.T) {
	limited := coord.Instance{ID: "worker", SessionID: "session", State: coord.StateUsageLimited, StateDetail: coord.StateDetail{Provider: "codex", ResetsAt: time.Unix(100, 0)}}
	with := func(change func(*coord.Instance)) coord.Instance {
		i := limited
		change(&i)
		return i
	}
	dismissed := func(o *inboxOrder, i coord.Instance) bool { return o.dismissals([]coord.Instance{i})[i.ID] }
	for _, test := range []struct {
		name  string
		seen  []coord.Instance
		alert bool
	}{
		{name: "new reset time", seen: []coord.Instance{with(func(i *coord.Instance) { i.StateDetail.ResetsAt = time.Unix(200, 0) })}},
		{name: "retry blip", seen: []coord.Instance{with(func(i *coord.Instance) { i.State, i.StateDetail = coord.StateWorking, coord.StateDetail{} })}},
		{name: "dialog", seen: []coord.Instance{with(func(i *coord.Instance) { i.State, i.StateDetail = coord.StateNeedsInput, coord.StateDetail{} })}},
		{name: "link drop", seen: []coord.Instance{with(func(i *coord.Instance) { i.State, i.LinkState = coord.StateAwaitingUser, coord.LinkDisconnected })}},
		{name: "missing from list", seen: []coord.Instance{{ID: "other", State: coord.StateWorking}}},
		{name: "new worker on the session", seen: []coord.Instance{with(func(i *coord.Instance) { i.ID = "replacement" })}},
		{name: "run finished", seen: []coord.Instance{with(func(i *coord.Instance) { i.State, i.StateDetail = coord.StateAwaitingUser, coord.StateDetail{} })}, alert: true},
		{name: "run failed", seen: []coord.Instance{with(func(i *coord.Instance) { i.State, i.StateDetail = coord.StateError, coord.StateDetail{} })}, alert: true},
		{name: "other provider", seen: []coord.Instance{with(func(i *coord.Instance) { i.StateDetail.Provider = "claude" })}, alert: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			order := new(inboxOrder)
			order.dismiss(summary(limited))
			for _, seen := range test.seen {
				order.dismissals([]coord.Instance{seen})
			}
			if got := dismissed(order, limited); got == test.alert {
				t.Fatalf("dismissed = %v, want %v", got, !test.alert)
			}
		})
	}
}

func TestDeferredInputHoldsUntilSomethingChanges(t *testing.T) {
	ready := coord.Instance{ID: "worker", SessionID: "session", State: coord.StateAwaitingUser}
	with := func(state string, pending int, link string) coord.Instance {
		i := ready
		i.State, i.PendingInputs, i.LinkState = state, pending, link
		return i
	}
	for _, test := range []struct {
		name      string
		seen      coord.Instance
		resurface bool
	}{
		{name: "unchanged", seen: ready},
		{name: "idle activity", seen: func() coord.Instance { i := ready; i.LastActivity = time.Unix(200, 0); return i }()},
		{name: "link drop", seen: with(coord.StateWorking, 0, coord.LinkDisconnected)},
		{name: "new run", seen: with(coord.StateWorking, 0, ""), resurface: true},
		{name: "new dialog", seen: with(coord.StateAwaitingUser, 1, ""), resurface: true},
		{name: "error", seen: with(coord.StateError, 0, ""), resurface: true},
	} {
		// A poll and the watcher must both notice, since a run can start and
		// finish while no browser is polling.
		for source, see := range map[string]func(*inboxOrder, coord.Instance){
			"poll":     func(o *inboxOrder, i coord.Instance) { o.dismissals([]coord.Instance{i}) },
			"update":   func(o *inboxOrder, i coord.Instance) { o.apply(i, time.Now()) },
			"baseline": func(o *inboxOrder, i coord.Instance) { o.baseline("g", []coord.Instance{i}) },
		} {
			t.Run(test.name+"/"+source, func(t *testing.T) {
				order := &inboxOrder{entries: map[string]inboxEntry{}}
				order.dismiss(summary(ready))
				see(order, test.seen)
				if got := order.dismissals([]coord.Instance{ready})[ready.ID]; got == test.resurface {
					t.Fatalf("deferred = %v, want %v", got, !test.resurface)
				}
			})
		}
	}
}

func TestDismissedLimitLeavesADialogInNeedsInput(t *testing.T) {
	limited := coord.Instance{ID: "worker", SessionID: "session", State: coord.StateUsageLimited, StateDetail: coord.StateDetail{Provider: "codex"}}
	order := &inboxOrder{}
	order.dismiss(summary(limited))
	limited.PendingInputs = 1
	if order.dismissals([]coord.Instance{limited})[limited.ID] {
		t.Fatal("a dialog should still ask for input")
	}
}

func TestDismissedLimitSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "dismissed-limits.json")
	limited := coord.Instance{ID: "worker", SessionID: "session", State: coord.StateUsageLimited, StateDetail: coord.StateDetail{Provider: "codex", ResetsAt: time.Unix(100, 0)}}
	before := new(inboxOrder)
	before.loadDismissed(path)
	before.dismiss(summary(limited))

	after := new(inboxOrder)
	after.loadDismissed(path)
	if !after.dismissals([]coord.Instance{limited})[limited.ID] {
		t.Fatal("expected the dismissal to survive a restart")
	}
	finished := limited
	finished.State, finished.StateDetail = coord.StateAwaitingUser, coord.StateDetail{}
	after.dismissals([]coord.Instance{finished})

	restarted := new(inboxOrder)
	restarted.loadDismissed(path)
	if restarted.dismissals([]coord.Instance{limited})[limited.ID] {
		t.Fatal("expected a finished run's dismissal to stay forgotten after a restart")
	}
}

func TestDismissalExpiresOnlyWhenNotLimited(t *testing.T) {
	limited := coord.Instance{ID: "worker", SessionID: "session", State: coord.StateUsageLimited, StateDetail: coord.StateDetail{Provider: "codex"}}
	old := time.Now().Add(-2 * dismissalTTL)
	order := &inboxOrder{dismissed: map[string]dismissal{"session": {Provider: "codex", At: old}, "gone": {Provider: "codex", At: old}}}
	if !order.dismissals([]coord.Instance{limited})[limited.ID] {
		t.Fatal("a long wait should stay dismissed")
	}
	if _, ok := order.dismissed["gone"]; ok {
		t.Fatal("expected an old record for a missing session to expire")
	}
}

func TestInboxKeepsReadyTransitionTime(t *testing.T) {
	older := coord.Instance{ID: "older", State: coord.StateAwaitingUser, LastActivity: time.Unix(10, 0)}
	newer := coord.Instance{ID: "newer", State: coord.StateAwaitingUser, LastActivity: time.Unix(20, 0)}
	order := new(inboxOrder)
	order.baseline("daemon", []coord.Instance{older, newer})

	// A whole run can happen between two reads of the ready list.
	older.State = coord.StateWorking
	order.apply(older, time.Unix(30, 0))
	older.State = coord.StateAwaitingUser
	becameReady := time.Unix(40, 0)
	order.apply(older, becameReady)

	// A ready worker can publish activity without becoming ready again.
	newer.LastActivity = time.Unix(50, 0)
	order.apply(newer, newer.LastActivity)
	items := []coord.Instance{older, newer}
	times := order.sortTimes("daemon", items)
	if !times[older.ID].Equal(becameReady) || !times[older.ID].After(times[newer.ID]) {
		t.Fatalf("expected the worker that just became ready to outrank unrelated activity: %v", times)
	}
	if times := order.sortTimes("new-daemon", items); !times[newer.ID].Equal(newer.LastActivity) {
		t.Fatalf("expected last activity as a fallback after a daemon restart: %v", times)
	}
}

func TestLeavingWorkingNotifies(t *testing.T) {
	working := coord.Instance{ID: "w", Name: "Build", SessionID: "s", State: coord.StateWorking}
	with := func(change func(*coord.Instance)) coord.Instance {
		i := working
		change(&i)
		return i
	}
	state := func(s string) coord.Instance { return with(func(i *coord.Instance) { i.State = s }) }
	limited := with(func(i *coord.Instance) {
		i.State, i.StateDetail = coord.StateUsageLimited, coord.StateDetail{Provider: "anthropic"}
	})
	for _, tc := range []struct {
		name      string
		from, to  coord.Instance
		dismissed bool
		want      string
	}{
		{name: "finished", from: working, to: state(coord.StateAwaitingUser), want: "awaiting user"},
		{name: "finished after a retry", from: state(coord.StateRetrying), to: state(coord.StateAwaitingUser), want: "awaiting user"},
		{name: "dialog", from: working, to: with(func(i *coord.Instance) { i.PendingInputs = 1 }), want: "needs input (1)"},
		{name: "failed", from: working, to: state(coord.StateError), want: "error"},
		{name: "paused", from: working, to: state(coord.StatePaused), want: "paused"},
		{name: "lost", from: working, to: with(func(i *coord.Instance) { i.LinkState = "lost" }), want: "disconnected"},
		{name: "exited", from: working, to: with(func(i *coord.Instance) { i.LinkState = coord.LinkExited }), want: "exited"},
		{name: "limited", from: working, to: limited, want: "usage limit: anthropic"},
		{name: "dismissed limit", from: working, to: limited, dismissed: true},
		{name: "retrying", from: working, to: state(coord.StateRetrying)},
		{name: "still working", from: working, to: working},
		{name: "started", from: state(coord.StateAwaitingUser), to: working},
		{name: "wasn't working", from: state(coord.StatePaused), to: state(coord.StateAwaitingUser)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := newEventHub()
			list, conversation := hub.subscribe(""), hub.subscribe("w")
			order := &inboxOrder{hub: hub}
			if tc.dismissed {
				order.dismiss(summary(limited))
			}
			order.baseline("daemon", []coord.Instance{tc.from})
			order.apply(tc.to, time.Now())
			order.apply(tc.to, time.Now()) // the same state again isn't news
			var want []streamNotice
			if tc.want != "" {
				want = []streamNotice{{eventStopped, `{"id":"w","name":"Build","status":"` + tc.want + `"}`}}
			}
			if _, got := list.take(); !slices.Equal(got, want) {
				t.Errorf("got %v, want %v", got, want)
			}
			if _, got := conversation.take(); len(got) != 0 {
				t.Errorf("conversation stream got %v", got)
			}
		})
	}
}
