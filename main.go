// Command herdr-cmd-status watches pane title changes on Herdr's event stream
// and shows a running and a finished icon in the Spaces row. `--ensure` starts
// a detached watcher unless one is already alive, and exits.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const source = "herdr-cmd-status"

// The Nerd Font terminal and xmark glyphs, and the done mark that herdr-radar's icon
// font gives finished agents. Escapes, because private-use characters are invisible in source.
var tokens = map[string]struct{ name, value string }{
	"running": {"space_cmd_running", "\uf489"},
	"done":    {"space_cmd_done", "\ue1c0"},
	"failed":  {"space_cmd_failed", "\uf00d"},
}

const (
	// exitToken is a pane token with the exit code of the pane's last long run.
	// Herdr Notch polls, so it misses the end mark that the prompt title replaces at once.
	exitToken  = "cmd_exit"
	stateToken = "cmd_state"
)

// pulse is half a beat of the running icon, which takes turns with a blank.
// Herdr Notch pulses its icon at the same rate.
const pulse = 350 * time.Millisecond

func pulseFrame(frame int) string {
	if frame%2 == 1 {
		// The braille blank, because Herdr trims a space to an empty token and
		// then drops the cell and the separator dot in front of it.
		return "⠀"
	}
	return tokens["running"].value
}

type config struct {
	DelaySeconds float64  `json:"delay_seconds"`
	Notify       bool     `json:"notify"`
	Skip         []string `json:"skip"`
}

var defaults = config{
	DelaySeconds: 5,
	Notify:       true,
	// Interactive programs wait for input, so "running" would be wrong. Agents and
	// remote shells report on their own.
	Skip: []string{
		"claude*", "codex", "gemini", "opencode",
		"nvim", "vim", "vi", "nano", "less", "more", "man",
		"ssh", "mosh", "limactl", "lima", "lazygit", "tig", "htop", "btop", "top", "fzf", "herdr",
	},
}

type env struct {
	herdrBin   string
	stateDir   string
	pidFile    string
	socketPath string
}

func mustEnv(name string) string {
	value := os.Getenv(name)
	if value == "" {
		log.Fatalf("%s is not set; run this from Herdr", name)
	}
	return value
}

func loadConfig() config {
	file := filepath.Join(os.Getenv("HERDR_PLUGIN_CONFIG_DIR"), "config.json")
	data, err := os.ReadFile(file)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("ignoring %s: %v", file, err)
		}
		return defaults
	}
	cfg := defaults
	if err := json.Unmarshal(data, &cfg); err != nil {
		log.Printf("ignoring %s: %v", file, err)
		return defaults
	}
	for _, pattern := range cfg.Skip {
		if _, err := path.Match(pattern, ""); err != nil {
			log.Printf("skip pattern %q in %s never matches: %v", pattern, file, err)
		}
	}
	return cfg
}

func alive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// The pidfile survives a reboot, and the OS can give its PID to another process.
func isWatcher(pid int) bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	out, err := exec.Command("ps", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && strings.Contains(string(out), exe)
}

func (e env) runningPid() int {
	data, err := os.ReadFile(e.pidFile)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 || !alive(pid) || !isWatcher(pid) {
		return 0
	}
	return pid
}

// claimPidFile takes the pidfile atomically, so two watchers that start together cannot both run.
// The link makes the pidfile appear with the PID already in it. A watcher that
// read an empty pidfile would take it as stale.
func (e env) claimPidFile() bool {
	tmp := e.pidFile + "." + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		log.Print(err)
		return false
	}
	defer func() { _ = os.Remove(tmp) }()
	for range 2 {
		err := os.Link(tmp, e.pidFile)
		if err == nil {
			return true
		}
		if !errors.Is(err, fs.ErrExist) || e.runningPid() != 0 {
			return false
		}
		_ = os.Remove(e.pidFile)
	}
	return false
}

func (e env) releasePidFile() {
	data, err := os.ReadFile(e.pidFile)
	if err == nil && strings.TrimSpace(string(data)) == strconv.Itoa(os.Getpid()) {
		_ = os.Remove(e.pidFile)
	}
}

func (e env) herdr(args ...string) []byte {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, e.herdrBin, args...).Output()
	if err != nil {
		log.Printf("herdr %s failed: %v", strings.Join(args[:min(2, len(args))], " "), err)
		return nil
	}
	return out
}

// reportToken sets one workspace token over the socket. The pulse writes several
// times a second, and a CLI call costs a process start each time.
func (e env) reportToken(ws, name, value string) error {
	conn, err := net.DialTimeout("unix", e.socketPath, 2*time.Second)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	req, _ := json.Marshal(map[string]any{
		"id":     "pulse",
		"method": "workspace.report_metadata",
		"params": map[string]any{"workspace_id": ws, "source": source, "tokens": map[string]string{name: value}},
	})
	if _, err := conn.Write(append(req, '\n')); err != nil {
		return err
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return err
	}
	var reply struct {
		Error any `json:"error"`
	}
	if err := json.Unmarshal(line, &reply); err != nil {
		return err
	}
	if reply.Error != nil {
		return fmt.Errorf("workspace.report_metadata: %v", reply.Error)
	}
	return nil
}

type workspace struct {
	ID        string            `json:"workspace_id"`
	Focused   bool              `json:"focused"`
	ActiveTab string            `json:"active_tab_id"`
	Tokens    map[string]string `json:"tokens"`
}

type event struct {
	Error any `json:"error"`
	Data  *struct {
		Type        string `json:"type"`
		WorkspaceID string `json:"workspace_id"`
		TabID       string `json:"tab_id"`
		PaneID      string `json:"pane_id"`
		Pane        *struct {
			PaneID        string `json:"pane_id"`
			WorkspaceID   string `json:"workspace_id"`
			TabID         string `json:"tab_id"`
			TerminalTitle string `json:"terminal_title"`
		} `json:"pane"`
	} `json:"data"`
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// textArg keeps a value from the terminal title from being read as a herdr
// flag. Any program in a pane can set that title. herdr accepts neither `--`
// nor `--flag=value`.
func textArg(s string) string {
	if strings.HasPrefix(s, "-") {
		return " " + s
	}
	return s
}

// watch runs the watcher until the Herdr server goes away, and returns the exit code.
func (e env) watch() int {
	if err := os.MkdirAll(e.stateDir, 0o755); err != nil {
		log.Print(err)
		return 1
	}
	if !e.claimPidFile() {
		return 0
	}
	defer e.releasePidFile()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)

	// One queue for every call to Herdr, so a workspace's token changes land in order.
	// A pulse frame queued after a clear would otherwise bring the icon back.
	queue := make(chan func(), 256)
	go func() {
		for fn := range queue {
			fn()
		}
	}()
	call := func(args ...string) { queue <- func() { e.herdr(args...) } }
	setTokens := func(ws string, set, clear []string) {
		args := []string{"workspace", "report-metadata", ws, "--source", source}
		for _, key := range set {
			args = append(args, "--token", tokens[key].name+"="+tokens[key].value)
		}
		for _, key := range clear {
			args = append(args, "--clear-token", tokens[key].name)
		}
		call(args...)
	}

	var workspaces []workspace
	var list struct {
		Result struct {
			Workspaces []workspace `json:"workspaces"`
		} `json:"result"`
	}
	if err := json.Unmarshal(e.herdr("workspace", "list"), &list); err != nil {
		log.Printf("cannot read workspace list: %v", err)
	} else {
		workspaces = list.Result.Workspaces
	}
	var focused, focusedTab string
	var done []string
	for _, ws := range workspaces {
		// A watcher that died mid-run left its running icons behind.
		if ws.Tokens[tokens["running"].name] != "" {
			setTokens(ws.ID, nil, []string{"running"})
		}
		if ws.Tokens[tokens["done"].name] != "" || ws.Tokens[tokens["failed"].name] != "" {
			done = append(done, ws.ID)
		}
		if ws.Focused {
			focused, focusedTab = ws.ID, ws.ActiveTab
		}
	}
	// A watcher that died left pane states that no tracker entry clears.
	var paneList struct {
		Result struct {
			Panes []struct {
				ID     string            `json:"pane_id"`
				Tokens map[string]string `json:"tokens"`
			} `json:"panes"`
		} `json:"result"`
	}
	if err := json.Unmarshal(e.herdr("pane", "list"), &paneList); err != nil {
		log.Printf("cannot read pane list: %v", err)
	}
	for _, p := range paneList.Result.Panes {
		if p.Tokens[stateToken] != "" {
			call("pane", "report-metadata", p.ID, "--source", source, "--clear-token", stateToken)
		}
	}

	cfg := loadConfig()
	fired := make(chan func())
	ticker := time.NewTicker(pulse)
	defer ticker.Stop()
	frame := 0
	tracker := NewTracker(TrackerConfig{
		Delay:  time.Duration(cfg.DelaySeconds * float64(time.Second)),
		Skip:   cfg.Skip,
		Notify: cfg.Notify,
		After: func(d time.Duration, fn func()) func() bool {
			return time.AfterFunc(d, func() { fired <- fn }).Stop
		},
		Tokens: setTokens,
		Notification: func(title, body string) {
			call("notification", "show", textArg(title), "--body", textArg(truncate(body, 120)), "--sound", "done")
		},
		Exit: func(pane string, code int) {
			if code == noCode {
				call("pane", "report-metadata", pane, "--source", source, "--clear-token", exitToken)
			} else {
				call("pane", "report-metadata", pane, "--source", source, "--token", exitToken+"="+strconv.Itoa(code))
			}
		},
		PaneState: func(pane, state string) {
			if state == "" {
				call("pane", "report-metadata", pane, "--source", source, "--clear-token", stateToken)
			} else {
				call("pane", "report-metadata", pane, "--source", source, "--token", stateToken+"="+state)
			}
		},
		Done: done,
	})
	if focused != "" {
		tracker.Focused(focused, focusedTab)
	}

	conn, err := net.Dial("unix", e.socketPath)
	if err != nil {
		log.Printf("socket error: %v", err)
		return 1
	}
	defer func() { _ = conn.Close() }()
	subscribe, _ := json.Marshal(map[string]any{
		"id":     "watch",
		"method": "events.subscribe",
		"params": map[string]any{"subscriptions": []map[string]string{
			{"type": "pane.updated"}, {"type": "pane.closed"}, {"type": "tab.closed"}, {"type": "tab.focused"}, {"type": "workspace.closed"},
		}},
	})
	if _, err := conn.Write(append(subscribe, '\n')); err != nil {
		log.Printf("socket error: %v", err)
		return 1
	}

	events := make(chan event)
	readErr := make(chan error, 1)
	go func() {
		r := bufio.NewReader(conn)
		for {
			line, err := r.ReadBytes('\n')
			if len(line) > 1 {
				var ev event
				if jerr := json.Unmarshal(line, &ev); jerr != nil {
					log.Printf("bad event: %v", jerr)
				} else {
					events <- ev
				}
			}
			if err != nil {
				readErr <- err
				return
			}
		}
	}()

	for {
		select {
		case fn := <-fired:
			fn()
		case <-ticker.C:
			running := tracker.Running()
			// A slow server backs the queue up. Dropping frames keeps the token changes moving.
			if len(running) == 0 || len(queue) > cap(queue)/2 {
				frame = 0
				continue
			}
			frame++
			value := pulseFrame(frame)
			for _, ws := range running {
				queue <- func() {
					if err := e.reportToken(ws, tokens["running"].name, value); err != nil {
						log.Printf("pulse: %v", err)
					}
				}
			}
		case ev := <-events:
			if ev.Error != nil {
				log.Printf("subscription error: %v", ev.Error)
				return 1
			}
			handle(tracker, ev)
		case err := <-readErr:
			// The server is gone. The next server's startup hook starts a new watcher.
			if errors.Is(err, io.EOF) {
				return 0
			}
			log.Printf("socket error: %v", err)
			return 1
		case <-signals:
			return 0
		}
	}
}

func handle(tracker *Tracker, ev event) {
	d := ev.Data
	if d == nil {
		return
	}
	switch d.Type {
	case "pane_updated":
		if d.Pane != nil {
			tracker.Title(d.Pane.PaneID, d.Pane.WorkspaceID, d.Pane.TabID, d.Pane.TerminalTitle)
		}
	case "pane_closed":
		id := d.PaneID
		if id == "" && d.Pane != nil {
			id = d.Pane.PaneID
		}
		tracker.PaneClosed(id)
	case "workspace_closed":
		tracker.WorkspaceClosed(d.WorkspaceID)
	case "tab_closed":
		tracker.TabClosed(d.WorkspaceID, d.TabID)
	case "tab_focused":
		tracker.Focused(d.WorkspaceID, d.TabID)
	}
}

func (e env) ensure() error {
	if e.runningPid() != 0 {
		return nil
	}
	if err := os.MkdirAll(e.stateDir, 0o755); err != nil {
		return err
	}
	logFile, err := os.OpenFile(filepath.Join(e.stateDir, "watch.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	// The watcher holds its own copy of the file descriptor.
	defer func() { _ = logFile.Close() }()
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func (e env) restart() error {
	if pid := e.runningPid(); pid != 0 {
		if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
			return err
		}
		// The new watcher can take the pidfile only after the old one exits.
		for i := 0; i < 20 && alive(pid); i++ {
			time.Sleep(100 * time.Millisecond)
		}
	}
	return e.ensure()
}

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	stateDir := mustEnv("HERDR_PLUGIN_STATE_DIR")
	e := env{
		herdrBin:   mustEnv("HERDR_BIN_PATH"),
		stateDir:   stateDir,
		pidFile:    filepath.Join(stateDir, "watch.pid"),
		socketPath: mustEnv("HERDR_SOCKET_PATH"),
	}
	mode := ""
	if len(os.Args) > 1 {
		mode = os.Args[1]
	}
	var err error
	switch mode {
	case "--ensure":
		err = e.ensure()
	case "--restart":
		err = e.restart()
	case "":
		os.Exit(e.watch())
	default:
		err = fmt.Errorf("unknown argument %q", mode)
	}
	if err != nil {
		log.Fatal(err)
	}
}
