package main

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestTextArg(t *testing.T) {
	tests := map[string]string{
		"make done":                "make done",
		"--position=top-left done": " --position=top-left done",
		"-x failed (exit 1)":       " -x failed (exit 1)",
		"":                         "",
	}
	for in, want := range tests {
		if got := textArg(in); got != want {
			t.Errorf("textArg(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPulseFrame(t *testing.T) {
	icon := tokens["running"].value
	for frame, want := range []string{icon, "⠀", icon} {
		if got := pulseFrame(frame); got != want {
			t.Errorf("pulseFrame(%d) = %q, want %q", frame, got, want)
		}
	}
}

func TestReportTokenSendsOneSocketRequest(t *testing.T) {
	// t.TempDir() can be longer than the macOS limit for a unix socket path.
	dir, err := os.MkdirTemp("", "hcs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	got := make(chan map[string]any, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		line, _ := bufio.NewReader(conn).ReadBytes('\n')
		var req map[string]any
		_ = json.Unmarshal(line, &req)
		got <- req
		_, _ = conn.Write([]byte(`{"id":"pulse","result":{}}` + "\n"))
	}()

	if err := (env{socketPath: sock}).reportToken("w1", "space_cmd_running", " "); err != nil {
		t.Fatal(err)
	}
	req := <-got
	params, _ := req["params"].(map[string]any)
	toks, _ := params["tokens"].(map[string]any)
	if req["method"] != "workspace.report_metadata" || params["workspace_id"] != "w1" ||
		params["source"] != source || toks["space_cmd_running"] != " " {
		t.Errorf("request = %v", req)
	}
}
