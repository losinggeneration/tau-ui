package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/losinggeneration/tau/rpc/client"
	"github.com/losinggeneration/tau/rpc/coord"
)

type inboxStatus struct {
	badge, session, link string
}

func statusOf(i coord.Instance) inboxStatus {
	return inboxStatus{badge: summary(i).Badge, session: i.SessionID, link: i.LinkState}
}

type inboxEntry struct {
	status inboxStatus
	since  time.Time
}

// inboxOrder watches worker transitions so a short run between two sidebar
// polls still moves its worker to the top when it becomes ready again.
type inboxOrder struct {
	mu         sync.Mutex
	generation string
	entries    map[string]inboxEntry
	// dismissed is keyed by session so it survives worker and Tau UI restarts.
	dismissed     map[string]dismissal
	dismissedPath string
	hub           *eventHub
}

// dismissal records what the user moved a session to Waiting from: a usage
// limit from Provider, or a deferred Input.
type dismissal struct {
	Provider string    `json:"provider,omitempty"`
	Input    string    `json:"input,omitempty"`
	At       time.Time `json:"at"`
}

// dismissalTTL drops records for sessions Tau no longer reports as waiting.
// It only needs to outlast a weekly provider quota and a long daemon outage.
const dismissalTTL = 30 * 24 * time.Hour

func dismissalOwner(i coord.Instance) string { return cmp.Or(i.SessionID, i.ID) }

// waitKey names what a card asks of the user and can move to Waiting, or
// nothing. A limit leaves out its reset time because Tau publishes a new one
// each time a retry hits the same limit.
func waitKey(i instance) string {
	switch {
	case i.Badge == "limited":
		return dismissalOwner(i.Instance) + "/" + i.StateDetail.Provider
	case instanceGroupIndex(i) == inputGroup:
		return dismissalOwner(i.Instance) + "/" + i.Label
	}
	return ""
}

func linkLost(i coord.Instance) bool {
	return i.LinkState != "" && i.LinkState != coord.LinkConnected
}

// endsDismissal reports whether a connected worker has finished its run. Other
// states can be a blip inside the run: Tau reports working while it retries a
// limit, and a disconnected worker's state is stale.
func endsDismissal(i coord.Instance) bool {
	return !linkLost(i) && (i.State == coord.StateAwaitingUser || i.State == coord.StateError)
}

// reconcile reports whether a worker still sits on what its session moved to
// Waiting, and forgets a record that no longer applies. Caller holds mu.
func (o *inboxOrder) reconcile(i coord.Instance) bool {
	owner := dismissalOwner(i)
	d, ok := o.dismissed[owner]
	if !ok {
		return false
	}
	var held, ended bool
	switch {
	case d.Input != "":
		// Any change is news, but a disconnected worker's state is stale.
		if !linkLost(i) {
			card := summary(i)
			held = instanceGroupIndex(card) == inputGroup && card.Label == d.Input
			ended = !held
		}
	case endsDismissal(i), i.State == coord.StateUsageLimited && i.StateDetail.Provider != d.Provider:
		ended = true
	default:
		// A dialog during the limit still needs an answer.
		held = i.State == coord.StateUsageLimited && i.PendingInputs == 0
	}
	if ended {
		delete(o.dismissed, owner)
		o.saveDismissed()
	}
	return held
}

// dismissals returns the workers the user moved to Waiting and expires records
// no worker holds.
func (o *inboxOrder) dismissals(items []coord.Instance) map[string]bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	active := make(map[string]bool, len(o.dismissed))
	held := make(map[string]bool, len(o.dismissed))
	for _, i := range items {
		if o.reconcile(i) {
			active[i.ID], held[dismissalOwner(i)] = true, true
		}
	}
	changed := false
	for owner, d := range o.dismissed {
		if !held[owner] && time.Since(d.At) > dismissalTTL {
			delete(o.dismissed, owner)
			changed = true
		}
	}
	if changed {
		o.saveDismissed()
	}
	return active
}

func (o *inboxOrder) dismiss(card instance) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.dismissed == nil {
		o.dismissed = make(map[string]dismissal)
	}
	d := dismissal{At: time.Now().UTC()}
	if card.Badge == "limited" {
		d.Provider = card.StateDetail.Provider
	} else {
		d.Input = card.Label
	}
	o.dismissed[dismissalOwner(card.Instance)] = d
	o.saveDismissed()
}

// statePath names a file in the Tau UI state directory, following the XDG
// state directory convention.
func statePath(name string) (string, error) {
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "tau-ui", name), nil
}

// loadDismissed restores dismissals. Without a readable file the UI still
// works, and limits alert again.
func (o *inboxOrder) loadDismissed(path string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.dismissedPath = path
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err == nil {
		err = json.Unmarshal(data, &o.dismissed)
	}
	if err != nil {
		o.dismissed = nil
		log.Printf("load dismissals: %v", err)
	}
}

// saveDismissed replaces the file atomically. Caller holds mu.
func (o *inboxOrder) saveDismissed() {
	if o.dismissedPath == "" {
		return
	}
	data, err := json.Marshal(o.dismissed)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(o.dismissedPath), 0o700)
	}
	if err == nil {
		err = os.WriteFile(o.dismissedPath+".tmp", data, 0o600)
	}
	if err == nil {
		err = os.Rename(o.dismissedPath+".tmp", o.dismissedPath)
	}
	if err != nil {
		log.Printf("save dismissals: %v", err)
	}
}

// dismiss moves a worker's usage limit or input request to Waiting. A stale
// card names one that has ended, so it changes nothing and the list refreshes.
func (a app) dismiss(w http.ResponseWriter, r *http.Request) {
	if !form(w, r) {
		return
	}
	id, key := r.PathValue("id"), r.PostForm.Get("key")
	err := a.rpc(r, 4*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		items, err := c.ListInstances(ctx)
		if err != nil {
			return err
		}
		if at := slices.IndexFunc(items, func(i coord.Instance) bool { return i.ID == id }); at >= 0 {
			if card := summary(items[at]); key != "" && card.WaitKey == key {
				a.inbox.dismiss(card)
			}
		}
		return nil
	})
	if err != nil {
		result(w, "", err)
		return
	}
	w.Header().Set("HX-Trigger", "instanceListRefresh")
	w.WriteHeader(http.StatusOK)
}

func (o *inboxOrder) apply(i coord.Instance, now time.Time) {
	held := o.reconcile(i) // a run can start and finish between sidebar polls
	status := statusOf(i)
	old, ok := o.entries[i.ID]
	if ok && old.status == status {
		return
	}
	o.entries[i.ID] = inboxEntry{status: status, since: now}
	wasWorking := ok && instanceGroupIndex(instance{Badge: old.status.badge}) == workingGroup
	// A dismissed limit comes back after each retry, and the user has already seen it.
	if card := summary(i); wasWorking && !held && instanceGroupIndex(card) != workingGroup {
		o.hub.send(eventStopped, "", map[string]string{"id": i.ID, "name": card.DisplayName(), "status": card.Label})
	}
}

func (o *inboxOrder) baseline(generation string, items []coord.Instance) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.generation = generation
	o.entries = make(map[string]inboxEntry, len(items))
	for _, i := range items {
		o.reconcile(i)
		o.entries[i.ID] = inboxEntry{status: statusOf(i), since: i.LastActivity}
	}
}

func (o *inboxOrder) sortTimes(generation string, items []coord.Instance) map[string]time.Time {
	o.mu.Lock()
	defer o.mu.Unlock()
	times := make(map[string]time.Time, len(items))
	for _, i := range items {
		times[i.ID] = i.LastActivity
		if entry, ok := o.entries[i.ID]; ok && o.generation == generation && entry.status == statusOf(i) {
			times[i.ID] = entry.since
		}
	}
	return times
}

func (o *inboxOrder) follow(ctx context.Context, socket string) {
	for ctx.Err() == nil {
		o.watch(ctx, socket)
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (o *inboxOrder) watch(ctx context.Context, socket string) {
	connect, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	c, err := client.NewCoordinatedClient(connect, socket)
	if err != nil {
		return // HTTP requests report if Tau can't be reached.
	}
	defer func() {
		if err := c.Close(); err != nil {
			log.Printf("close Tau instance watcher: %v", err)
		}
	}()
	items, err := c.WatchInstances(connect)
	if err != nil {
		return // Fall back to last activity while the watcher is unavailable.
	}
	o.baseline(c.Generation(), items)
	defer o.baseline("", nil)
	o.hub.publish(eventInstances, "") // catch up on changes missed while disconnected
	for {
		select {
		case <-ctx.Done():
			return
		case f, ok := <-c.Events():
			if !ok {
				return
			}
			if f.Type != coord.TypeInstanceUpdate {
				continue
			}
			o.hub.publish(eventInstances, "")
			o.hub.publish(eventConversation, f.InstanceID) // the heading shows its state
			o.mu.Lock()
			if f.Instance == nil {
				delete(o.entries, f.InstanceID)
			} else {
				o.apply(*f.Instance, time.Now().UTC())
			}
			o.mu.Unlock()
		}
	}
}
