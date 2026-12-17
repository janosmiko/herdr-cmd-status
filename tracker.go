package main

import (
	"fmt"
	"log"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Shells write these at the start of the terminal title (shell/cmd-status.*).
const (
	RunMark  = "⏵"
	DoneMark = "⏹"
)

type titleKind int

const (
	titleOther titleKind = iota
	titleRun
	titleDone
)

type parsedTitle struct {
	kind    titleKind
	command string
	code    int
}

func parseTitle(title string) parsedTitle {
	if cmd, ok := strings.CutPrefix(title, RunMark+" "); ok {
		return parsedTitle{kind: titleRun, command: cmd}
	}
	if rest, ok := strings.CutPrefix(title, DoneMark+" "); ok {
		n := 0
		for n < len(rest) && rest[n] >= '0' && rest[n] <= '9' {
			n++
		}
		if code, err := strconv.Atoi(rest[:n]); err == nil {
			return parsedTitle{kind: titleDone, code: code}
		}
	}
	return parsedTitle{kind: titleOther}
}

func commandName(command string) string {
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return ""
	}
	return path.Base(fields[0])
}

// noCode marks a run that ended without an exit status.
const noCode = -1

func finishTitle(name string, code int) string {
	switch code {
	case noCode:
		return name + " finished"
	case 0:
		return name + " done"
	default:
		return fmt.Sprintf("%s failed (exit %d)", name, code)
	}
}

// TrackerConfig holds the settings and callbacks of a Tracker.
type TrackerConfig struct {
	Delay  time.Duration
	Skip   []string
	Notify bool
	// After runs fn once d has passed and returns a function that cancels it.
	After        func(d time.Duration, fn func()) (stop func() bool)
	Tokens       func(workspace string, set, clear []string)
	Notification func(title, body string)
	// Exit reports how a long run of a pane ended, noCode when unknown. Herdr Notch reads it.
	Exit func(pane string, code int)
	// PaneState sets a pane's run state for the tab bar of janosmiko/herdr: running, done or failed. "" clears it.
	PaneState func(pane, state string)
	// Done lists the workspaces that already show a finished icon.
	Done []string
}

type pane struct {
	workspace string
	tab       string
	command   string
	name      string
	stop      func() bool // nil once the delay has passed
}

// Tracker turns title changes into token and notification calls. A command
// shows as running only after Delay, so short commands never flash an icon.
// It is not safe for concurrent use. Call it and its timers from one goroutine.
type Tracker struct {
	cfg     TrackerConfig
	panes   map[string]*pane
	running map[string]map[string]bool // workspace -> pane IDs
	// workspace -> tabs with a finished run that you did not see yet. The tab ""
	// stands for any tab, because an earlier watcher's icons have no tab.
	done    map[string]map[string]bool
	focused string // tab
	// Panes that show done or failed until you see their tab.
	finished map[string]place
}

type place struct{ workspace, tab string }

// NewTracker returns a Tracker for cfg.
func NewTracker(cfg TrackerConfig) *Tracker {
	t := &Tracker{
		cfg:      cfg,
		panes:    map[string]*pane{},
		running:  map[string]map[string]bool{},
		done:     map[string]map[string]bool{},
		finished: map[string]place{},
	}
	for _, ws := range cfg.Done {
		t.done[ws] = map[string]bool{"": true}
		log.Printf("done: adopt ws=%s", ws)
	}
	return t
}

func (t *Tracker) skipped(name string) bool {
	for _, pattern := range t.cfg.Skip {
		if ok, _ := path.Match(pattern, name); ok {
			return true
		}
	}
	return false
}

func (t *Tracker) start(paneID, workspace, tab, command string) {
	name := commandName(command)
	if name == "" || t.skipped(name) {
		return
	}
	p := &pane{workspace: workspace, tab: tab, command: command, name: name}
	p.stop = t.cfg.After(t.cfg.Delay, func() {
		// The timer can fire after its run ended, when stop came too late.
		if t.panes[paneID] != p || p.stop == nil {
			return
		}
		p.stop = nil
		if t.running[workspace] == nil {
			t.running[workspace] = map[string]bool{}
		}
		t.running[workspace][paneID] = true
		delete(t.finished, paneID)
		t.cfg.PaneState(paneID, "running")
		if len(t.done[workspace]) > 0 {
			log.Printf("done: run clear ws=%s held=%v", workspace, t.done[workspace])
		}
		delete(t.done, workspace)
		t.cfg.Tokens(workspace, []string{"running"}, []string{"done", "failed"})
	})
	t.panes[paneID] = p
}

// finish ends the run of a pane. quiet means the pane is gone, so it only tidies up.
func (t *Tracker) finish(paneID string, code int, quiet bool) {
	p := t.panes[paneID]
	if p == nil {
		return
	}
	delete(t.panes, paneID)
	if p.stop != nil {
		p.stop()
		return
	}
	set := t.running[p.workspace]
	delete(set, paneID)
	var clear []string
	if len(set) == 0 {
		delete(t.running, p.workspace)
		clear = []string{"running"}
	}
	showDone := !quiet && p.tab != t.focused
	var tokens []string
	if showDone {
		if t.done[p.workspace] == nil {
			t.done[p.workspace] = map[string]bool{}
		}
		t.done[p.workspace][p.tab] = true
		log.Printf("done: set ws=%s tab=%q pane=%s cmd=%q code=%d focused=%q", p.workspace, p.tab, paneID, p.name, code, t.focused)
		mark, other := "done", "failed"
		if code > 0 {
			mark, other = "failed", "done"
		}
		tokens = []string{mark}
		clear = append(clear, other)
		t.finished[paneID] = place{p.workspace, p.tab}
		t.cfg.PaneState(paneID, mark)
	} else if !quiet {
		t.cfg.PaneState(paneID, "")
	}
	if showDone || len(clear) > 0 {
		t.cfg.Tokens(p.workspace, tokens, clear)
	}
	if !quiet {
		t.cfg.Exit(paneID, code)
	}
	if showDone && t.cfg.Notify {
		t.cfg.Notification(finishTitle(p.name, code), p.command)
	}
}

// Title handles a new terminal title of a pane.
func (t *Tracker) Title(paneID, workspace, tab, title string) {
	parsed := parseTitle(title)
	switch parsed.kind {
	case titleRun:
		if p := t.panes[paneID]; p != nil && p.command == parsed.command {
			return
		}
		t.finish(paneID, noCode, false)
		t.start(paneID, workspace, tab, parsed.command)
	case titleDone:
		t.finish(paneID, parsed.code, false)
	default:
		t.finish(paneID, noCode, false)
	}
}

// PaneClosed drops the run of a closed pane.
func (t *Tracker) PaneClosed(paneID string) {
	t.finish(paneID, noCode, true)
	delete(t.finished, paneID)
}

// TabClosed drops the runs of a closed tab, and its done icon, which no tab can clear now.
// Herdr sends no pane_closed for the panes of a closed tab.
func (t *Tracker) TabClosed(workspace, tab string) {
	for id, p := range t.panes {
		if p.tab == tab {
			t.finish(id, noCode, true)
		}
	}
	for id, at := range t.finished {
		if at.tab == tab {
			delete(t.finished, id)
		}
	}
	if tabs := t.done[workspace]; tabs[tab] {
		log.Printf("done: tab closed ws=%s tab=%q left=%v", workspace, tab, tabs)
		delete(tabs, tab)
		if len(tabs) == 0 {
			delete(t.done, workspace)
			t.cfg.Tokens(workspace, nil, []string{"done", "failed"})
		}
	}
}

// WorkspaceClosed forgets a closed workspace. Its tokens went with it, so there is nothing to clear.
func (t *Tracker) WorkspaceClosed(workspace string) {
	for id, p := range t.panes {
		if p.workspace == workspace {
			if p.stop != nil {
				p.stop()
			}
			delete(t.panes, id)
		}
	}
	delete(t.running, workspace)
	delete(t.done, workspace)
	for id, at := range t.finished {
		if at.workspace == workspace {
			delete(t.finished, id)
		}
	}
}

// Running returns the workspaces that show the running icon, sorted.
func (t *Tracker) Running() []string {
	ws := make([]string, 0, len(t.running))
	for id := range t.running {
		ws = append(ws, id)
	}
	slices.Sort(ws)
	return ws
}

// Focused handles a tab switch, which Herdr also sends for a workspace switch.
func (t *Tracker) Focused(workspace, tab string) {
	t.focused = tab
	for id, at := range t.finished {
		if at.tab == tab {
			delete(t.finished, id)
			t.cfg.PaneState(id, "")
		}
	}
	tabs := t.done[workspace]
	if !tabs[tab] && !tabs[""] {
		if len(tabs) > 0 {
			log.Printf("done: focus kept ws=%s tab=%q held=%v", workspace, tab, tabs)
		}
		return
	}
	log.Printf("done: focus clear ws=%s tab=%q held=%v", workspace, tab, tabs)
	delete(tabs, tab)
	delete(tabs, "")
	if len(tabs) == 0 {
		delete(t.done, workspace)
		t.cfg.Tokens(workspace, nil, []string{"done", "failed"})
	}
}
