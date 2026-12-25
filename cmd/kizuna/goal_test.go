package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAGoalIsOneLineAndGoesWithItsConversation(t *testing.T) {
	root := isolatePeers(t)
	home := Profile{Name: "code", Provider: "codex", Command: "codex"}
	lockDir := livePeerInstance(t, root, home, "run-1", t.TempDir())
	cfg := Config{Profiles: []Profile{home}}

	if _, err := setGoal(cfg, "x"); err == nil || !strings.Contains(err.Error(), "not running inside") {
		t.Fatalf("a goal for nobody: %v", err)
	}
	t.Setenv(instanceDirEnv, lockDir)
	goal := func() string {
		t.Helper()
		peers := collectPeers(cfg)
		if len(peers) != 1 {
			t.Fatalf("%d peers", len(peers))
		}
		return peers[0].Goal
	}
	if goal() != "" {
		t.Fatalf("goal = %q before one was set", goal())
	}
	var out bytes.Buffer
	if err := goalCommand(cfg, []string{"Move dashboards", " to their\nown tables "}, &out); err != nil || !strings.Contains(out.String(), "Move dashboards to their own tables") {
		t.Fatalf("%q (%v)", out.String(), err)
	}
	if goal() != "Move dashboards to their own tables" {
		t.Fatalf("goal = %q", goal())
	}
	if _, err := setGoal(cfg, strings.Repeat("é", goalRunes+1)); err == nil || goal() == "" {
		t.Fatalf("a goal that is too long: %v", err)
	}
	// The conversation it was written in was cleared since.
	if got := readGoal(lockDir, "another"); got != "" {
		t.Fatalf("another conversation has the goal %q", got)
	}
	if text, err := callMessagingTool(cfg, "set_goal", map[string]string{"goal": " "}); err != nil || text != "the goal is gone" || goal() != "" {
		t.Fatalf("%q (%v), goal %q", text, err, goal())
	}
	if _, err := setGoal(cfg, ""); err != nil {
		t.Fatalf("taking away what is not there: %v", err)
	}
	if err := goalCommand(cfg, nil, &out); err == nil {
		t.Fatal("no goal was taken for one")
	}
	if err := os.WriteFile(filepath.Join(lockDir, goalFile), []byte("{"), 0600); err != nil || goal() != "" {
		t.Fatalf("half a file gives %q (%v)", goal(), err)
	}
}
