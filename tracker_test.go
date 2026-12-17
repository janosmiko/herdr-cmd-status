package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

type fakeClock struct {
	pending map[int]func()
	next    int
}

func (c *fakeClock) after(_ time.Duration, fn func()) func() bool {
	c.next++
	id := c.next
	c.pending[id] = fn
	return func() bool {
		_, ok := c.pending[id]
		delete(c.pending, id)
		return ok
	}
}

func (c *fakeClock) fire() {
	fns := c.pending
	c.pending = map[int]func(){}
	for _, fn := range fns {
		fn()
	}
}

type harness struct {
	tracker *Tracker
	clock   *fakeClock
	actions []string
	states  []string
}

func setup(t *testing.T, change func(*TrackerConfig)) *harness {
	t.Helper()
	h := &harness{clock: &fakeClock{pending: map[int]func(){}}}
	cfg := TrackerConfig{
		Delay:  5 * time.Second,
		Skip:   []string{"nvim", "ssh", "claude*"},
		Notify: true,
		After:  h.clock.after,
		Tokens: func(ws string, set, clear []string) {
			h.actions = append(h.actions, fmt.Sprintf("tokens %s set=%s clear=%s", ws, strings.Join(set, ","), strings.Join(clear, ",")))
		},
		Notification: func(title, body string) {
			h.actions = append(h.actions, fmt.Sprintf("notify %s: %s", title, body))
		},
		Exit: func(pane string, code int) {
			h.actions = append(h.actions, fmt.Sprintf("exit %s %d", pane, code))
		},
		PaneState: func(pane, state string) {
			h.states = append(h.states, pane+"="+state)
		},
	}
	if change != nil {
		change(&cfg)
	}
	h.tracker = NewTracker(cfg)
	return h
}

func (h *harness) take() []string {
	a := h.actions
	h.actions = nil
	return a
}

func (h *harness) expect(t *testing.T, want ...string) {
	t.Helper()
	if got := h.take(); !slices.Equal(got, want) {
		t.Errorf("actions:\n got %q\nwant %q", got, want)
	}
}

func run(cmd string) string { return RunMark + " " + cmd }
func done(code int) string  { return fmt.Sprintf("%s %d ~/project", DoneMark, code) }

func TestParseTitle(t *testing.T) {
	tests := []struct {
		title string
		want  parsedTitle
	}{
		{run("make build"), parsedTitle{kind: titleRun, command: "make build"}},
		{run("echo a\nb"), parsedTitle{kind: titleRun, command: "echo a\nb"}},
		{done(3), parsedTitle{kind: titleDone, code: 3}},
		{DoneMark + " 12abc", parsedTitle{kind: titleDone, code: 12}},
		{DoneMark + " +5", parsedTitle{kind: titleOther}},
		{DoneMark + " x", parsedTitle{kind: titleOther}},
		{"~/project", parsedTitle{kind: titleOther}},
		{"", parsedTitle{kind: titleOther}},
	}
	for _, tt := range tests {
		if got := parseTitle(tt.title); got != tt.want {
			t.Errorf("parseTitle(%q) = %+v, want %+v", tt.title, got, tt.want)
		}
	}
}

func TestShortCommandEmitsNothing(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("ls -la"))
	h.tracker.Title("w1:p1", "w1", "w1:t1", done(0))
	if len(h.clock.pending) != 0 {
		t.Errorf("timer still pending")
	}
	h.expect(t)
}

func TestLongCommandRunsThenFinishes(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Focused("w9", "w9:t1")
	h.take()
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make build"))
	h.clock.fire()
	h.expect(t, "tokens w1 set=running clear=done,failed")
	h.tracker.Title("w1:p1", "w1", "w1:t1", done(0))
	h.expect(t, "tokens w1 set=done clear=running,failed", "exit w1:p1 0", "notify make done: make build")
}

func TestFailedCommandNotification(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("npm test"))
	h.clock.fire()
	h.take()
	h.tracker.Title("w1:p1", "w1", "w1:t1", done(2))
	h.expect(t, "tokens w1 set=failed clear=running,done", "exit w1:p1 2", "notify npm failed (exit 2): npm test")
}

func TestOtherTitleEndsRunWithUnknownCode(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make"))
	h.clock.fire()
	h.take()
	h.tracker.Title("w1:p1", "w1", "w1:t1", "user@host: ~")
	h.expect(t, "tokens w1 set=done clear=running,failed", "exit w1:p1 -1", "notify make finished: make")
}

func TestOtherTabOfFocusedWorkspaceGetsDoneIcon(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Focused("w1", "w1:t1")
	h.tracker.Title("w1:p2", "w1", "w1:t2", run("sleep 10"))
	h.clock.fire()
	h.take()
	h.tracker.Title("w1:p2", "w1", "w1:t2", done(1))
	h.expect(t, "tokens w1 set=failed clear=running,done", "exit w1:p2 1", "notify sleep failed (exit 1): sleep 10")
	// Another tab of the workspace leaves the mark. The command's own tab clears it.
	h.tracker.Focused("w1", "w1:t3")
	h.expect(t)
	h.tracker.Focused("w1", "w1:t2")
	h.expect(t, "tokens w1 set= clear=done,failed")
}

func TestDoneIconStaysUntilEveryFinishedTabIsSeen(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Focused("w9", "w9:t1")
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make a"))
	h.tracker.Title("w1:p2", "w1", "w1:t2", run("make b"))
	h.clock.fire()
	h.tracker.Title("w1:p1", "w1", "w1:t1", done(0))
	h.tracker.Title("w1:p2", "w1", "w1:t2", done(0))
	h.take()
	h.tracker.Focused("w1", "w1:t1")
	h.expect(t)
	h.tracker.Focused("w1", "w1:t2")
	h.expect(t, "tokens w1 set= clear=done,failed")
}

func TestFocusedTabGetsNoDoneIcon(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Focused("w1", "w1:t1")
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make"))
	h.clock.fire()
	h.take()
	h.tracker.Title("w1:p1", "w1", "w1:t1", done(0))
	h.expect(t, "tokens w1 set= clear=running", "exit w1:p1 0")
}

func TestFocusedFinishWithOtherPaneRunningKeepsTokens(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Focused("w1", "w1:t1")
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make a"))
	h.tracker.Title("w1:p2", "w1", "w1:t1", run("make b"))
	h.clock.fire()
	h.take()
	h.tracker.Title("w1:p1", "w1", "w1:t1", done(0))
	h.expect(t, "exit w1:p1 0")
}

func TestFocusClearsDoneIconOnce(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make"))
	h.clock.fire()
	h.tracker.Title("w1:p1", "w1", "w1:t1", done(0))
	h.take()
	h.tracker.Focused("w1", "w1:t1")
	h.tracker.Focused("w2", "w2:t1")
	h.tracker.Focused("w1", "w1:t1")
	h.expect(t, "tokens w1 set= clear=done,failed")
}

func TestDoneIconFromEarlierWatcherClearsOnFocus(t *testing.T) {
	h := setup(t, func(c *TrackerConfig) { c.Done = []string{"w3"} })
	h.tracker.Focused("w3", "w3:t1")
	h.expect(t, "tokens w3 set= clear=done,failed")
}

func TestRunningIconStaysWhileAnotherPaneRuns(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make a"))
	h.tracker.Title("w1:p2", "w1", "w1:t1", run("make b"))
	h.clock.fire()
	h.take()
	h.tracker.Title("w1:p1", "w1", "w1:t1", done(0))
	h.expect(t, "tokens w1 set=done clear=failed", "exit w1:p1 0", "notify make done: make a")
	h.tracker.Title("w1:p2", "w1", "w1:t1", done(1))
	h.expect(t, "tokens w1 set=failed clear=running,done", "exit w1:p2 1", "notify make failed (exit 1): make b")
}

func TestRunningListsWorkspacesWithALongRun(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Title("w2:p1", "w2", "w2:t1", run("make a"))
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make b"))
	h.tracker.Title("w3:p1", "w3", "w3:t1", run("go test"))
	if got := h.tracker.Running(); len(got) != 0 {
		t.Errorf("Running() before the delay = %q, want none", got)
	}
	h.clock.fire()
	if got := h.tracker.Running(); !slices.Equal(got, []string{"w1", "w2", "w3"}) {
		t.Errorf("Running() = %q", got)
	}
	h.tracker.Title("w2:p1", "w2", "w2:t1", done(0))
	if got := h.tracker.Running(); !slices.Equal(got, []string{"w1", "w3"}) {
		t.Errorf("Running() after w2 finished = %q", got)
	}
}

func TestSkippedCommandsAreNotTracked(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("nvim foo"))
	h.tracker.Title("w1:p2", "w1", "w1:t1", run("/usr/bin/ssh host"))
	h.tracker.Title("w1:p3", "w1", "w1:t1", run("claude-work --resume"))
	if len(h.clock.pending) != 0 {
		t.Errorf("skipped command started a timer")
	}
	h.expect(t)
}

func TestSkippedCommandEndsRunInProgress(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make"))
	h.clock.fire()
	h.take()
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("ssh host"))
	h.expect(t, "tokens w1 set=done clear=running,failed", "exit w1:p1 -1", "notify make finished: make")
}

func TestRepeatedRunTitleDoesNotRestart(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make"))
	h.clock.fire()
	h.take()
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make"))
	if len(h.clock.pending) != 0 {
		t.Errorf("repeated title started a timer")
	}
	h.expect(t)
}

func TestClosedPaneDropsRunQuietly(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make"))
	h.clock.fire()
	h.take()
	h.tracker.PaneClosed("w1:p1")
	h.expect(t, "tokens w1 set= clear=running")
}

func TestClosedWorkspaceDropsItsRunsWithoutCalls(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make"))
	h.clock.fire()
	h.take()
	h.tracker.WorkspaceClosed("w1")
	h.expect(t)
	if got := h.tracker.Running(); len(got) != 0 {
		t.Errorf("Running() = %q, want none", got)
	}
}

// Herdr sends only tab_closed for the panes of a closed tab.
func TestClosedTabDropsItsRunsAndItsDoneIcon(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Focused("w9", "w9:t1")
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make a"))
	h.tracker.Title("w1:p2", "w1", "w1:t2", run("make b"))
	h.tracker.Title("w1:p3", "w1", "w1:t3", run("make c"))
	h.clock.fire()
	h.tracker.Title("w1:p3", "w1", "w1:t3", done(0))
	h.take()
	h.tracker.TabClosed("w1", "w1:t1")
	h.expect(t)
	h.tracker.TabClosed("w1", "w1:t2")
	h.expect(t, "tokens w1 set= clear=running")
	h.tracker.TabClosed("w1", "w1:t3")
	h.expect(t, "tokens w1 set= clear=done,failed")
}

func TestNotifyOff(t *testing.T) {
	h := setup(t, func(c *TrackerConfig) { c.Notify = false })
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make"))
	h.clock.fire()
	h.take()
	h.tracker.Title("w1:p1", "w1", "w1:t1", done(0))
	h.expect(t, "tokens w1 set=done clear=running,failed", "exit w1:p1 0")
}

// A timer that fires after its run ended must not show the running icon.
func TestStaleTimerIsIgnored(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make"))
	var stale func()
	for _, fn := range h.clock.pending {
		stale = fn
	}
	h.tracker.Title("w1:p1", "w1", "w1:t1", done(0))
	stale()
	h.expect(t)
}

func (h *harness) expectStates(t *testing.T, want ...string) {
	t.Helper()
	got := h.states
	h.states = nil
	if !slices.Equal(got, want) {
		t.Errorf("pane states:\n got %q\nwant %q", got, want)
	}
}

func TestPaneStateFollowsALongRunUntilItsTabIsSeen(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Focused("w1", "w1:t1")
	h.tracker.Title("w1:p2", "w1", "w1:t2", run("make"))
	h.expectStates(t)
	h.clock.fire()
	h.expectStates(t, "w1:p2=running")
	h.tracker.Title("w1:p2", "w1", "w1:t2", done(2))
	h.expectStates(t, "w1:p2=failed")
	h.tracker.Focused("w1", "w1:t3")
	h.expectStates(t)
	h.tracker.Focused("w1", "w1:t2")
	h.expectStates(t, "w1:p2=")
	h.tracker.Focused("w1", "w1:t2")
	h.expectStates(t)
}

func TestPaneStateOfAFinishInTheFocusedTabClearsAtOnce(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Focused("w1", "w1:t1")
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make"))
	h.clock.fire()
	h.tracker.Title("w1:p1", "w1", "w1:t1", done(0))
	h.expectStates(t, "w1:p1=running", "w1:p1=")
}

func TestShortRunSetsNoPaneState(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("ls"))
	h.tracker.Title("w1:p1", "w1", "w1:t1", done(0))
	h.expectStates(t)
}

func TestNewRunReplacesTheDonePaneState(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Focused("w9", "w9:t1")
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make a"))
	h.clock.fire()
	h.tracker.Title("w1:p1", "w1", "w1:t1", done(0))
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make b"))
	h.clock.fire()
	h.expectStates(t, "w1:p1=running", "w1:p1=done", "w1:p1=running")
	h.tracker.Title("w1:p1", "w1", "w1:t1", done(0))
	h.tracker.Focused("w1", "w1:t1")
	h.expectStates(t, "w1:p1=done", "w1:p1=")
}

func TestClosedPaneAndTabSetNoPaneState(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Focused("w9", "w9:t1")
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make"))
	h.tracker.Title("w1:p2", "w1", "w1:t2", run("make"))
	h.clock.fire()
	h.tracker.Title("w1:p2", "w1", "w1:t2", done(0))
	h.states = nil
	h.tracker.PaneClosed("w1:p1")
	h.tracker.TabClosed("w1", "w1:t2")
	h.tracker.Focused("w1", "w1:t2")
	h.expectStates(t)
}

func TestFinishedPanesArePrunedWhenTheirPaneOrWorkspaceCloses(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Focused("w9", "w9:t1")
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make a"))
	h.tracker.Title("w2:p1", "w2", "w2:t1", run("make b"))
	h.clock.fire()
	h.tracker.Title("w1:p1", "w1", "w1:t1", done(0))
	h.tracker.Title("w2:p1", "w2", "w2:t1", done(1))
	h.states = nil
	h.tracker.PaneClosed("w1:p1")
	h.tracker.WorkspaceClosed("w2")
	if len(h.tracker.finished) != 0 {
		t.Errorf("finished = %v, want empty", h.tracker.finished)
	}
	h.tracker.Focused("w1", "w1:t1")
	h.expectStates(t)
}

func TestShortRunKeepsTheDonePaneState(t *testing.T) {
	h := setup(t, nil)
	h.tracker.Focused("w9", "w9:t1")
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("make"))
	h.clock.fire()
	h.tracker.Title("w1:p1", "w1", "w1:t1", done(0))
	h.tracker.Title("w1:p1", "w1", "w1:t1", run("ls"))
	h.tracker.Title("w1:p1", "w1", "w1:t1", done(0))
	h.expectStates(t, "w1:p1=running", "w1:p1=done")
	h.tracker.Focused("w1", "w1:t1")
	h.expectStates(t, "w1:p1=")
}
