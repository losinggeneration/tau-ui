package main

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/losinggeneration/tau/rpc/client"
	"github.com/losinggeneration/tau/rpc/coord"
)

// machineCookie remembers the sidebar's machine filter as url.Values with
// one "machine" per pick.
const machineCookie = "tau-ui-machines"

// pickedMachines is the sidebar's machine filter. A request with filter=1
// sets it, with a machine param per pick and none for every machine, and the
// cookie remembers it for the requests after.
func pickedMachines(w http.ResponseWriter, r *http.Request) []string {
	q := r.URL.Query()
	if q.Has("filter") {
		picked := slices.DeleteFunc(q["machine"], func(m string) bool { return m == "" })
		c := &http.Cookie{Name: machineCookie, Path: "/", HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteLaxMode}
		if len(picked) == 0 {
			c.MaxAge = -1
		} else {
			c.Value, c.MaxAge = url.Values{"machine": picked}.Encode(), 400*24*60*60
		}
		http.SetCookie(w, c)
		return picked
	}
	c, err := r.Cookie(machineCookie)
	if err != nil {
		return nil
	}
	v, _ := url.ParseQuery(c.Value)
	return v["machine"]
}

// filterLink stores a filter that came in a page's address, then sends the
// browser back to the address without it. Otherwise a reload or Back would
// put that filter back over whatever the sidebar picked since.
func filterLink(w http.ResponseWriter, r *http.Request) bool {
	q := r.URL.Query()
	if !q.Has("filter") || r.Header.Get("HX-Request") != "" {
		return false
	}
	pickedMachines(w, r)
	q.Del("filter")
	q.Del("machine")
	to := r.URL.Path
	if len(q) > 0 {
		to += "?" + q.Encode()
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
	return true
}

// errKeepList stops a list refresh that couldn't list the nodes while a
// filter is on. Without the nodes it would show every machine under a
// label that still names the filter.
var errKeepList = errors.New("keep the list")

// keepList answers 204 for errKeepList, which htmx leaves unswapped.
func keepList(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, errKeepList) {
		return false
	}
	w.WriteHeader(http.StatusNoContent)
	return true
}

// machineView is the sidebar's machine filter: every node, what runs on
// each, and which ones the filter keeps. nil means one machine, so there's
// nothing to filter.
type machineView struct {
	Nodes []machineChoice
	// Picked is what the filter keeps, in node order. Empty keeps every
	// machine.
	Picked []string
	// Total counts the running instances on every machine.
	Total int
	local string
}

type machineChoice struct {
	coord.Node
	Count  int
	Counts []projectStatusCount
	Picked bool
	// Toggle is the query that flips this machine in the filter.
	Toggle string
}

// newMachineView counts cards per node and keeps the picks that still name
// a node. Picking every node is the same as picking none.
func newMachineView(nodes []coord.Node, picked []string, cards []instance) *machineView {
	if len(nodes) < 2 {
		return nil
	}
	m := &machineView{local: coord.LocalNodeName}
	if at := slices.IndexFunc(nodes, func(n coord.Node) bool { return n.Local }); at >= 0 {
		m.local = nodes[at].Name
	}
	for _, n := range nodes {
		if slices.Contains(picked, n.Name) {
			m.Picked = append(m.Picked, n.Name)
		}
	}
	if len(m.Picked) == len(nodes) {
		m.Picked = nil
	}
	live := runningCards(cards)
	m.Total = len(live)
	for _, n := range nodes {
		var on []instance
		for _, card := range live {
			if m.nameOf(card) == n.Name {
				on = append(on, card)
			}
		}
		m.Nodes = append(m.Nodes, machineChoice{Node: n, Count: len(on), Counts: statusCounts(on), Picked: m.Has(n.Name), Toggle: m.toggle(nodes, n.Name)})
	}
	return m
}

// nameOf is the node a card runs on. Tau leaves Node empty for this
// machine.
func (m *machineView) nameOf(i instance) string { return cmp.Or(i.Node, m.local) }

func (m *machineView) Has(name string) bool { return slices.Contains(m.Picked, name) }

func (m *machineView) toggle(nodes []coord.Node, name string) string {
	q := url.Values{"filter": {"1"}}
	for _, n := range nodes {
		if (n.Name == name) != m.Has(n.Name) {
			q.Add("machine", n.Name)
		}
	}
	return q.Encode()
}

// filter keeps the picked machines' cards. A nil view keeps them all.
func (m *machineView) filter(cards []instance) []instance {
	if m == nil || len(m.Picked) == 0 {
		return cards
	}
	return slices.DeleteFunc(slices.Clone(cards), func(i instance) bool { return !m.Has(m.nameOf(i)) })
}

// Summary labels the filter's button.
func (m *machineView) Summary() string {
	switch n := len(m.Picked); {
	case n == 0:
		return "All machines"
	case n <= 2:
		return strings.Join(m.Picked, ", ")
	default:
		return m.Picked[0] + " +" + strconv.Itoa(n-1)
	}
}

// Only is the query that filters to just this machine.
func (c machineChoice) Only() string {
	return url.Values{"filter": {"1"}, "machine": {c.Name}}.Encode()
}

func (c machineChoice) Online() bool { return nodeOnline(c.Node) }

func nodeOnline(n coord.Node) bool { return n.Local || n.State == coord.NodeConnected }

// nodeState says how Tau reaches a node, with its reason when it can't.
func nodeState(n coord.Node) string {
	if nodeOnline(n) {
		return "connected"
	}
	state := strings.ReplaceAll(cmp.Or(n.State, "unknown"), "_", " ")
	if n.Detail != "" {
		state += ": " + n.Detail
	}
	return state
}

func runningCards(cards []instance) []instance {
	return slices.DeleteFunc(slices.Clone(cards), func(i instance) bool { return i.LinkState == coord.LinkExited })
}

// statusCounts are the activity counts a project row shows, for any set of
// cards.
func statusCounts(cards []instance) []projectStatusCount {
	var counts [waitingGroup + 1]int
	for _, card := range cards {
		if i := instanceGroupIndex(card); i < len(counts) {
			counts[i]++
		}
	}
	var out []projectStatusCount
	for i, n := range counts {
		if n > 0 {
			out = append(out, projectStatusCount{Key: instanceGroupOrder[i].Key, Count: n})
		}
	}
	return out
}

// machineCount is one machine on a project row.
type machineCount struct {
	Name   string
	Online bool
	Count  int
}

// projectMachines names the machines each project row runs on, in node
// order. One machine shows none.
func (m *machineView) projectMachines(groups []projectActivityGroup, cards []instance, a app) {
	if m == nil {
		return
	}
	byProject, _ := a.projectGroups(cards, "")
	for gi := range groups {
		for ri := range groups[gi].Rows {
			row := &groups[gi].Rows[ri]
			at := slices.IndexFunc(byProject, func(g projectGroup) bool { return g.Project.ID == row.Project.ID })
			if at < 0 {
				continue
			}
			for _, n := range m.Nodes {
				count := 0
				for _, card := range byProject[at].Items {
					if m.nameOf(card) == n.Name {
						count++
					}
				}
				if count > 0 {
					row.Machines = append(row.Machines, machineCount{Name: n.Name, Online: n.Online(), Count: count})
				}
			}
		}
	}
}

// needsYou is one entry in the list at the top of Instances.
type needsYou struct {
	instance
	ProjectName string
	// Machine is empty with only one machine.
	Machine string
}

// needsYou lists the cards that need attention or input, with the project
// each belongs to, or its folder outside every project.
func (a app) needsYou(reg registry, m *machineView) []needsYou {
	var cards []instance
	for _, g := range reg.Groups {
		if g.Key == instanceGroupOrder[attentionGroup].Key || g.Key == instanceGroupOrder[inputGroup].Key {
			cards = append(cards, g.Items...)
		}
	}
	if len(cards) == 0 {
		return nil
	}
	names := map[string]string{}
	groups, _ := a.projectGroups(cards, "")
	for _, g := range groups {
		for _, card := range g.Items {
			names[card.ID] = g.Project.Name
		}
	}
	out := make([]needsYou, 0, len(cards))
	for _, card := range cards {
		item := needsYou{instance: card, ProjectName: cmp.Or(names[card.ID], projectName(card.CWD))}
		if m != nil {
			item.Machine = m.nameOf(card)
		}
		out = append(out, item)
	}
	return out
}

// SidebarURL reloads the sidebar's current view. The filter's links add
// their query to it.
func (v pageView) SidebarURL() string {
	switch {
	case v.Project != nil:
		return "/sidebar?project=" + url.QueryEscape(v.Project.ID) + "&active=" + url.QueryEscape(v.ID)
	case v.Projects != nil:
		return "/sidebar?view=projects"
	default:
		return "/sidebar?active=" + url.QueryEscape(v.ID)
	}
}

// StartPick is the node the start panel starts on: the filter's one pick
// when that's another machine, else this machine ("").
func (v pageView) StartPick() string {
	if v.Machines == nil || len(v.Machines.Picked) != 1 {
		return ""
	}
	name := v.Machines.Picked[0]
	at := slices.IndexFunc(v.Nodes, func(n coord.Node) bool { return n.Name == name })
	if at < 0 || v.Nodes[at].Local {
		return ""
	}
	return name
}

// StartPicked reports whether the start panel's node choice starts on n.
func (v pageView) StartPicked(n coord.Node) bool {
	if pick := v.StartPick(); pick != "" {
		return n.Name == pick
	}
	return n.Local
}

// machineRow is one machine on the Machines page.
type machineRow struct {
	coord.Node
	Running  int
	Counts   []projectStatusCount
	Projects []machineProject
	Picked   bool
}

type machineProject struct {
	Name  string
	Count int
}

func (r machineRow) Online() bool  { return nodeOnline(r.Node) }
func (r machineRow) State() string { return nodeState(r.Node) }

func (r machineRow) Platform() string {
	if r.OS == "" {
		return ""
	}
	return r.OS + "/" + r.Arch
}

// LastSeen is how long ago Tau last heard from the node.
func (r machineRow) LastSeen() string {
	if r.LastContact.IsZero() {
		return ""
	}
	switch d := time.Since(r.LastContact); {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return strconv.Itoa(int(d.Minutes())) + " min ago"
	case d < 48*time.Hour:
		return strconv.Itoa(int(d.Hours())) + " h ago"
	default:
		return r.LastContact.Local().Format("Jan 2, 15:04")
	}
}

// OnlyURL opens Instances filtered to this machine.
func (r machineRow) OnlyURL() string {
	return "/?" + url.Values{"filter": {"1"}, "machine": {r.Name}}.Encode()
}

// machineRows lists every node with its running instances by project.
func (a app) machineRows(m *machineView, cards []instance) []machineRow {
	if m == nil {
		return nil
	}
	live := runningCards(cards)
	var rows []machineRow
	for _, n := range m.Nodes {
		var on []instance
		for _, card := range live {
			if m.nameOf(card) == n.Name {
				on = append(on, card)
			}
		}
		row := machineRow{Node: n.Node, Running: len(on), Counts: statusCounts(on), Picked: n.Picked}
		groups, other := a.projectGroups(on, "")
		for _, g := range groups {
			if len(g.Items) > 0 {
				row.Projects = append(row.Projects, machineProject{Name: g.Project.Name, Count: len(g.Items)})
			}
		}
		if len(other) > 0 {
			row.Projects = append(row.Projects, machineProject{Name: "Other folders", Count: len(other)})
		}
		rows = append(rows, row)
	}
	return rows
}

// machinesPage lists every machine Tau knows, in the main pane, with the
// sidebar beside it as on the Instances page.
func (a app) machinesPage(w http.ResponseWriter, r *http.Request) {
	if filterLink(w, r) {
		return
	}
	v := pageView{MachinesPage: true}
	picked := pickedMachines(w, r)
	err := a.rpc(r, 6*time.Second, func(ctx context.Context, c *client.CoordinatedClient) error {
		cards, err := a.loadCards(ctx, c, "")
		if err != nil {
			return err
		}
		v.Nodes, v.NodesError = startNodes(ctx, c)
		v.Machines = newMachineView(v.Nodes, picked, cards)
		v.Registry = registryOf(v.Machines.filter(cards), "")
		v.Registry.NeedsYou = a.needsYou(v.Registry, v.Machines)
		v.MachineRows = a.machineRows(v.Machines, cards)
		return nil
	})
	if err != nil {
		v.Registry.Error = err.Error()
	}
	render(w, "page", v)
}
