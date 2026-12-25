package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// An agent's goal is one line it writes about what it is working for, so that
// somebody with eight of them open knows which is which. A title says what the
// conversation was about when it started, which is often hours old.
// doc/agent-messaging.md, "What an agent is for".

const (
	goalFile  = "goal.json"
	goalRunes = 160
)

// instanceGoal lives in the instance's directory and goes with it. Session is
// the conversation it was written in, so a cleared one does not keep the goal of
// the one before.
type instanceGoal struct {
	Goal    string `json:"goal"`
	Session string `json:"session,omitempty"`
}

func readGoal(lockDir, session string) string {
	data, err := os.ReadFile(filepath.Join(lockDir, goalFile))
	if err != nil {
		return ""
	}
	var held instanceGoal
	if json.Unmarshal(data, &held) != nil || held.Session != session {
		return ""
	}
	return held.Goal
}

// setGoal writes the goal of the instance this process runs inside. An empty one
// takes it away.
func setGoal(cfg Config, text string) (string, error) {
	lockDir := selfInstanceDir(cfg)
	if lockDir == "" {
		return "", errors.New("this is not running inside a kizuna-launched session, so there is no agent to give a goal")
	}
	goal := strings.Join(strings.Fields(text), " ")
	if goal == "" {
		if err := os.Remove(filepath.Join(lockDir, goalFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		return "the goal is gone", nil
	}
	if len([]rune(goal)) > goalRunes {
		return "", fmt.Errorf("a goal is one line of at most %d characters, and this one has %d", goalRunes, len([]rune(goal)))
	}
	held := instanceGoal{Goal: goal}
	for _, p := range collectPeers(cfg) {
		if p.Self {
			held.Session = p.Session
		}
	}
	data, err := json.Marshal(held)
	if err != nil {
		return "", err
	}
	if err := writeFileAtomic(filepath.Join(lockDir, goalFile), append(data, '\n')); err != nil {
		return "", err
	}
	return "your goal is now: " + goal, nil
}

func goalCommand(cfg Config, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New(`usage: kizuna goal "<one line>"   (kizuna goal "" takes it away)`)
	}
	summary, err := setGoal(cfg, strings.Join(args, " "))
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, summary)
	return err
}
