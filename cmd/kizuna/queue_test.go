package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func testTicket(command string) queueTicket {
	return queueTicket{PID: os.Getpid(), Command: command, Since: time.Now()}
}

func mustJoin(t *testing.T, name string, slots int, command string) *queueMember {
	t.Helper()
	member, err := joinQueue(name, slots, testTicket(command), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(member.leave)
	return member
}

func TestQueueAdmitsTheFirstSlotsTicketsAndLetsTheNextInWhenOneLeaves(t *testing.T) {
	isolatePeers(t)
	first := mustJoin(t, "heavy", 2, "one")
	second := mustJoin(t, "heavy", 0, "two")
	third := mustJoin(t, "heavy", 0, "three")

	for _, tc := range []struct {
		member *queueMember
		ahead  int
	}{{first, 0}, {second, 1}, {third, 2}} {
		ahead, standing, err := tc.member.standing()
		if err != nil {
			t.Fatal(err)
		}
		if ahead != tc.ahead || standing.Slots != 2 || len(standing.Tickets) != 3 {
			t.Fatalf("ahead %d (want %d), slots %d, tickets %d", ahead, tc.ahead, standing.Slots, len(standing.Tickets))
		}
	}

	first.leave()
	ahead, _, err := third.standing()
	if err != nil {
		t.Fatal(err)
	}
	if ahead != 1 {
		t.Fatalf("after the first left, the third has %d ahead, want 1 (inside the two slots)", ahead)
	}
}

func TestQueueSweepsATicketWhoseOwnerDiedAndKeepsALiveOne(t *testing.T) {
	isolatePeers(t)
	live := mustJoin(t, "push:x@main", 1, "live")

	// A ticket nobody holds a lock on is what a killed process leaves behind.
	dead := filepath.Join(live.dir, queueTicketPrefix+"000000000000")
	data, _ := json.Marshal(queueTicket{Seq: 0, PID: 1, Command: "dead"})
	if err := os.WriteFile(dead, data, 0600); err != nil {
		t.Fatal(err)
	}

	ahead, standing, err := live.standing()
	if err != nil {
		t.Fatal(err)
	}
	if ahead != 0 || len(standing.Tickets) != 1 || standing.Tickets[0].Command != "live" {
		t.Fatalf("ahead %d, tickets %+v: the dead ticket should have been swept, the live one kept", ahead, standing.Tickets)
	}
	if _, err := os.Stat(dead); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the dead ticket is still on disk: %v", err)
	}
}

func TestQueueKeepsItsSlotCountWhileSomebodyIsInIt(t *testing.T) {
	isolatePeers(t)
	first := mustJoin(t, "gate", 1, "one")
	var notes bytes.Buffer
	second, err := joinQueue("gate", 3, testTicket("two"), &notes)
	if err != nil {
		t.Fatal(err)
	}
	defer second.leave()
	if !strings.Contains(notes.String(), "is in use, so --slots 3 is not applied") {
		t.Fatalf("notes = %q", notes.String())
	}
	if _, standing, _ := first.standing(); standing.Slots != 1 {
		t.Fatalf("slots = %d, want 1", standing.Slots)
	}

	first.leave()
	second.leave()
	third := mustJoin(t, "gate", 3, "three")
	if _, standing, _ := third.standing(); standing.Slots != 3 {
		t.Fatalf("an empty queue should take the new count; slots = %d", standing.Slots)
	}
}

func TestQueueWaitGivesUpAfterItsTimeoutNamingWhoHolds(t *testing.T) {
	isolatePeers(t)
	mustJoin(t, "push:x@main", 1, "the holder")
	waiter := mustJoin(t, "push:x@main", 0, "the waiter")

	clock := time.Now()
	now := func() time.Time {
		clock = clock.Add(time.Second)
		return clock
	}
	var notes bytes.Buffer
	err := waiter.waitTurn(2*time.Second, &notes, now)
	if err == nil || !strings.Contains(err.Error(), "gave up after 2s, 1st in line") || !strings.Contains(err.Error(), "the holder") {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(notes.String(), "waiting, 1st in line (1 slot(s))") {
		t.Fatalf("notes = %q", notes.String())
	}
}

func TestQueueWaitReturnsAtOnceWhenASlotIsFree(t *testing.T) {
	isolatePeers(t)
	member := mustJoin(t, "solo", 0, "alone")
	var notes bytes.Buffer
	if err := member.waitTurn(time.Second, &notes, time.Now); err != nil {
		t.Fatal(err)
	}
	if notes.Len() != 0 {
		t.Fatalf("a caller that never waited should say nothing; notes = %q", notes.String())
	}
}

func TestQueueTicketStaysLockedUntilItsOwnerLeaves(t *testing.T) {
	isolatePeers(t)
	member := mustJoin(t, "lockcheck", 1, "held")
	probe, err := os.OpenFile(member.path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		t.Fatal("a held ticket could be locked by a probe")
	}
	member.leave()
	if _, err := os.Stat(member.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("leave should remove the ticket: %v", err)
	}
}

func TestQueueNamesAreChecked(t *testing.T) {
	for _, name := range []string{"heavy", "push:kumiko@main", "a.b_c-d"} {
		if err := validQueueName(name); err != nil {
			t.Fatalf("%q: %v", name, err)
		}
	}
	for _, name := range []string{"", "Heavy", "../x", "-x", "a/b", strings.Repeat("a", 81)} {
		if validQueueName(name) == nil {
			t.Fatalf("%q should be refused", name)
		}
	}
}

func TestPushQueueNameIsTheSameForEverySpellingOfOneRemote(t *testing.T) {
	want := "push:github.com.masshirodev.kumiko@main"
	for _, url := range []string{
		"git@github.com:masshirodev/kumiko.git",
		"https://github.com/masshirodev/kumiko.git",
		"https://github.com/masshirodev/kumiko",
		"ssh://git@github.com/masshirodev/kumiko.git",
		"https://user@github.com/masshirodev/kumiko.git/",
	} {
		if got := pushQueueName(url, "main"); got != want {
			t.Fatalf("%s -> %s, want %s", url, got, want)
		}
	}
	if got := pushQueueName("/srv/git/team/kumiko.git", "Feature/X"); got != "push:team.kumiko@feature-x" {
		t.Fatalf("local path -> %s", got)
	}
	if got := pushQueueName("https://github.com/o/r.git", strings.Repeat("b", 100)); len(got) > 80 || validQueueName(got) != nil {
		t.Fatalf("a long branch must still give a valid name: %q", got)
	}
}

func TestQueueNamePrintsTheQueueAPushWouldWaitIn(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", dir},
		{"-C", dir, "remote", "add", "origin", "git@github.com:masshirodev/kumiko.git"},
	} {
		if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, output)
		}
	}
	t.Chdir(dir)
	for _, remote := range []string{"origin", "https://github.com/masshirodev/kumiko.git"} {
		var stdout bytes.Buffer
		if err := queueCommand([]string{"name", remote, "main"}, &stdout, io.Discard); err != nil {
			t.Fatal(err)
		}
		if got := stdout.String(); got != "push:github.com.masshirodev.kumiko@main\n" {
			t.Fatalf("%s -> %q", remote, got)
		}
	}
	for _, args := range [][]string{{"name"}, {"name", "origin"}, {"name", "-x", "main"}, {"name", "origin", "main", "more"}, {"name", "nowhere", "main"}} {
		if err := queueCommand(args, io.Discard, io.Discard); err == nil {
			t.Fatalf("%v should be refused", args)
		}
	}
}

func TestQueueArgumentHelpers(t *testing.T) {
	own, command, found := splitAtDashes([]string{"heavy", "--slots", "2", "--", "yarn", "--slots", "9"})
	if !found || strings.Join(own, " ") != "heavy --slots 2" || strings.Join(command, " ") != "yarn --slots 9" {
		t.Fatalf("own %v command %v found %v", own, command, found)
	}
	rest, values, err := takeRepeatedFlag([]string{"-c", "a=1", "origin", "-c", "b=2", "main"}, "-c")
	if err != nil || strings.Join(rest, " ") != "origin main" || strings.Join(values, ",") != "a=1,b=2" {
		t.Fatalf("rest %v values %v err %v", rest, values, err)
	}
	if _, _, err := takeRepeatedFlag([]string{"-c"}, "-c"); err == nil {
		t.Fatal("a -c with no value should be refused")
	}
	for n, want := range map[int]string{1: "1st", 2: "2nd", 3: "3rd", 4: "4th", 11: "11th", 12: "12th", 13: "13th", 21: "21st", 112: "112th"} {
		if got := ordinal(n); got != want {
			t.Fatalf("ordinal(%d) = %s", n, got)
		}
	}
	if _, err := parseQueueTimeout("soon", true); err == nil {
		t.Fatal("a bad duration should be refused")
	}
	if timeout, err := parseQueueTimeout("", false); err != nil || timeout != 0 {
		t.Fatalf("no timeout = %v, %v", timeout, err)
	}
}

func TestQueueRunRunsTheCommandAndReturnsItsExitStatus(t *testing.T) {
	isolatePeers(t)
	out := filepath.Join(t.TempDir(), "ran")
	if err := queueCommand([]string{"run", "solo", "--", "sh", "-c", "echo ran > " + out}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(out); strings.TrimSpace(string(data)) != "ran" {
		t.Fatalf("the command did not run: %q", data)
	}
	err := queueCommand([]string{"run", "solo", "--", "sh", "-c", "exit 3"}, &bytes.Buffer{}, &bytes.Buffer{})
	var status exitStatus
	if !errors.As(err, &status) || status.code != 3 {
		t.Fatalf("err = %v, want exit status 3", err)
	}
	for _, args := range [][]string{{"run", "solo"}, {"run", "solo", "--"}, {"run", "--", "true"}, {"run", "solo", "--slots", "0", "--", "true"}} {
		if queueCommand(args, &bytes.Buffer{}, &bytes.Buffer{}) == nil {
			t.Fatalf("%v should be refused", args)
		}
	}
}

func TestQueueRunHoldsTheSlotForTheCommandItsChildInherits(t *testing.T) {
	isolatePeers(t)
	holder := mustJoin(t, "inherit", 1, "holder")
	// The command gets the ticket as fd 3; a lock taken through another open
	// file description must still fail while the command runs.
	cmd := exec.Command("sh", "-c", "sleep 0.3")
	cmd.ExtraFiles = []*os.File{holder.ticket}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	holder.ticket.Close()
	holder.ticket = nil
	probe, err := os.OpenFile(holder.path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		t.Fatal("with the parent's descriptor closed, the child should still hold the ticket")
	}
	_ = cmd.Wait()
	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("after the child exited the ticket should be free: %v", err)
	}
}

func TestQueueListShowsRunningAndWaitingInOrder(t *testing.T) {
	isolatePeers(t)
	var out bytes.Buffer
	if err := queueList("", false, &out); err != nil || !strings.Contains(out.String(), "No queue has anyone in it.") {
		t.Fatalf("empty list: %q, %v", out.String(), err)
	}
	mustJoin(t, "heavy", 1, "yarn run check")
	mustJoin(t, "heavy", 0, "yarn run test")

	out.Reset()
	if err := queueList("", false, &out); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	running, waiting := strings.Index(text, "running"), strings.Index(text, "waiting 1st")
	if running < 0 || waiting < running || !strings.Contains(text, "yarn run check") {
		t.Fatalf("list = %q", text)
	}

	out.Reset()
	if err := queueCommand([]string{"ls", "heavy", "--json"}, &out, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	var standings []queueStanding
	if err := json.Unmarshal(out.Bytes(), &standings); err != nil || len(standings) != 1 || len(standings[0].Tickets) != 2 {
		t.Fatalf("json = %s, %v", out.String(), err)
	}
	if queueCommand([]string{"ls", "Bad Name"}, &out, &bytes.Buffer{}) == nil {
		t.Fatal("a bad name should be refused")
	}
}

func TestPeersShowWhichQueueAnInstanceWaitsInThroughItsProcessChain(t *testing.T) {
	peers := []peer{{ID: "ultra/run-1", PID: 100}, {ID: "pro/run-2", PID: 200}}
	parents := map[int]int{1001: 1000, 1000: 100, 2001: 200}
	parent := func(pid int) (int, bool) {
		next, ok := parents[pid]
		return next, ok
	}
	annotatePeerQueues(peers, []queueStanding{{
		Name:  "push:x@main",
		Slots: 1,
		Tickets: []queueTicket{
			{Seq: 1, PID: 2001},
			{Seq: 2, PID: 1001},
			{Seq: 3, PID: 9999},
		},
	}}, parent)
	if peers[0].Queue != "waiting push:x@main (1st)" || peers[1].Queue != "running push:x@main" {
		t.Fatalf("queues = %q, %q", peers[0].Queue, peers[1].Queue)
	}
}

func TestQueuePushWaitsRebasesOntoWhatLandedAndPushes(t *testing.T) {
	isolatePeers(t)
	root := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		full := append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)
		output, err := exec.Command("git", full...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	origin := filepath.Join(root, "origin.git")
	if output, err := exec.Command("git", "init", "-q", "--bare", "-b", "main", origin).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
	clone := func(name string) string {
		dir := filepath.Join(root, name)
		if output, err := exec.Command("git", "clone", "-q", origin, dir).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, output)
		}
		git(dir, "config", "user.name", "t")
		git(dir, "config", "user.email", "t@t")
		return dir
	}
	seed := clone("seed")
	git(seed, "commit", "-q", "--allow-empty", "-m", "base")
	git(seed, "push", "-q", "origin", "main")

	behind := clone("behind")
	if err := os.WriteFile(filepath.Join(behind, "b.txt"), []byte("b\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(behind, "add", "b.txt")
	git(behind, "commit", "-q", "-m", "add b")

	// Somebody else's push lands after `behind` branched.
	git(seed, "commit", "-q", "--allow-empty", "-m", "landed first")
	git(seed, "push", "-q", "origin", "main")

	wd, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(wd) })
	if err := os.Chdir(behind); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if err := queueCommand([]string{"push", "origin", "main"}, &bytes.Buffer{}, &stderr); err != nil {
		t.Fatalf("push: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(stderr.String(), "rebasing onto") {
		t.Fatalf("expected a rebase; stderr = %q", stderr.String())
	}
	if got := git(origin, "log", "--format=%s", "main"); got != "add b\nlanded first\nbase" {
		t.Fatalf("origin main =\n%s", got)
	}

	// A dirty tree is refused before it queues.
	if err := os.WriteFile(filepath.Join(behind, "b.txt"), []byte("changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	err := queueCommand([]string{"push", "origin", "main"}, &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "uncommitted changes") {
		t.Fatalf("dirty push: %v", err)
	}
	if queueCommand([]string{"push", "origin"}, &bytes.Buffer{}, &bytes.Buffer{}) == nil {
		t.Fatal("push with no branch should be refused")
	}
}

func TestAllQueueStandingsReadsEveryQueueSomebodyIsIn(t *testing.T) {
	isolatePeers(t)
	if standings, err := allQueueStandings(); err != nil || len(standings) != 0 {
		t.Fatalf("no queues dir yet: %v, %v", standings, err)
	}
	mustJoin(t, "heavy", 2, "check")
	empty := mustJoin(t, "idle", 1, "gone")
	empty.leave()
	standings, err := allQueueStandings()
	if err != nil {
		t.Fatal(err)
	}
	if len(standings) != 1 || standings[0].Name != "heavy" || standings[0].Slots != 2 {
		t.Fatalf("standings = %+v, want only heavy", standings)
	}
}

func TestQueuePushAbortsAConflictingRebaseAndPushesNothing(t *testing.T) {
	isolatePeers(t)
	root := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		full := append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)
		if output, err := exec.Command("git", full...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	origin := filepath.Join(root, "origin.git")
	if output, err := exec.Command("git", "init", "-q", "--bare", "-b", "main", origin).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
	write := func(dir, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "shared.txt"), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var dirs []string
	for _, name := range []string{"one", "two"} {
		dir := filepath.Join(root, name)
		if output, err := exec.Command("git", "clone", "-q", origin, dir).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, output)
		}
		git(dir, "config", "user.name", "t")
		git(dir, "config", "user.email", "t@t")
		dirs = append(dirs, dir)
	}
	git(dirs[0], "commit", "-q", "--allow-empty", "-m", "base")
	git(dirs[0], "push", "-q", "origin", "main")
	git(dirs[1], "pull", "-q", "origin", "main")
	for index, dir := range dirs {
		write(dir, []string{"one\n", "two\n"}[index])
		git(dir, "add", "shared.txt")
		git(dir, "commit", "-q", "-m", "edit shared")
	}
	git(dirs[0], "push", "-q", "origin", "main")

	wd, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(wd) })
	if err := os.Chdir(dirs[1]); err != nil {
		t.Fatal(err)
	}
	err := queueCommand([]string{"push", "origin", "main"}, &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "conflicts in:\n  shared.txt") || !strings.Contains(err.Error(), "nothing was pushed") {
		t.Fatalf("err = %v", err)
	}
	status, _ := exec.Command("git", "-C", dirs[1], "status", "--porcelain").Output()
	if len(strings.TrimSpace(string(status))) != 0 {
		t.Fatalf("the rebase should have been aborted cleanly; status = %q", status)
	}
	if _, err := os.Stat(filepath.Join(dirs[1], ".git", "rebase-merge")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a rebase is still in progress")
	}
}

func TestQueueRunInsideASlotOfTheSameQueueRunsAtOnce(t *testing.T) {
	isolatePeers(t)
	// The outer holder takes the only slot; the inner run is what a script
	// that queues itself does when it is already run under the queue.
	mustJoin(t, "heavy", 1, "outer")
	t.Setenv(queuesHeldEnv, "push:x@main, heavy")
	out := filepath.Join(t.TempDir(), "inner")
	done := make(chan error, 1)
	go func() {
		done <- queueCommand([]string{"run", "heavy", "--", "sh", "-c", `printf %s "$KIZUNA_QUEUES" > ` + out}, &bytes.Buffer{}, &bytes.Buffer{})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a run of a queue this process already holds waited on its own parent's slot")
	}
	if data, _ := os.ReadFile(out); string(data) != "push:x@main,heavy" {
		t.Fatalf("the command saw KIZUNA_QUEUES=%q, want the held list unchanged and without duplicates", data)
	}
}

func TestQueueRunTellsItsCommandWhichQueuesItHolds(t *testing.T) {
	isolatePeers(t)
	t.Setenv(queuesHeldEnv, "")
	out := filepath.Join(t.TempDir(), "env")
	if err := queueCommand([]string{"run", "heavy", "--", "sh", "-c", `printf %s "$KIZUNA_QUEUES" > ` + out}, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(out); string(data) != "heavy" {
		t.Fatalf("KIZUNA_QUEUES = %q, want heavy", data)
	}
	t.Setenv(queuesHeldEnv, "heavy")
	if holdsQueue("push:x@main") || !holdsQueue("heavy") {
		t.Fatal("holdsQueue must match whole names only")
	}
}
