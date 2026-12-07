package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

// Queues are named, first-come semaphores that processes on this machine wait
// on: `push:kumiko@main` with one slot, so two agents never push one branch at
// once, or `heavy` with two, so three type checks never run together
// (doc/queues.md).
//
// A queue is a directory under the shared config base (configBase, the one
// the watchdog uses, so every profile's sessions see the same queues). Each
// caller creates a ticket file in arrival order and holds an exclusive flock
// on it for as long as it waits or runs. The first N live tickets, N being the
// queue's slot count, may run. A ticket whose lock nobody holds belongs to a
// process that has died, and the next caller to look sweeps it: the kernel
// releases a flock when its holder exits however it exits, so there is no
// lease to expire and no pid to guess about.
//
// The lock is on an open file description, so a command `queue run` starts
// inherits it (ExtraFiles): if kizuna itself is killed, the slot stays held
// until the command really exits.

const queueUsage = `usage:
  kizuna queue run <name> [--slots N] [--timeout D] -- <command> [args...]
  kizuna queue push [--queue NAME] [--timeout D] [-c key=value]... <remote> <branch>
  kizuna queue name <remote> <branch>
  kizuna queue ls [<name>] [--json]`

const (
	queueTicketPrefix = "t-"
	queueLockFile     = "queue.lock"
	queueNextFile     = "next"
	queueSlotsFile    = "slots"
	queuePoll         = 250 * time.Millisecond
	// queuesHeldEnv names the queues a process already holds a slot of,
	// comma-separated, as kizuna passes it to every command it runs in a slot.
	queuesHeldEnv = "KIZUNA_QUEUES"
)

var queueNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._:@-]{0,79}$`)

// queueTicket is what a ticket file holds: who is waiting or running, for
// `queue ls` and `kizuna peers`.
type queueTicket struct {
	Seq     int64     `json:"seq"`
	PID     int       `json:"pid"`
	Command string    `json:"command"`
	Folder  string    `json:"folder,omitempty"`
	Since   time.Time `json:"since"`
}

// queueMember is one caller's place in a queue: its ticket file, held locked
// from joinQueue until leave.
type queueMember struct {
	name   string
	dir    string
	path   string
	seq    int64
	ticket *os.File
}

// queueStanding is a queue as one look at it saw it: its slots, and its live
// tickets in arrival order. The first Slots of them hold a slot.
type queueStanding struct {
	Name    string        `json:"name"`
	Slots   int           `json:"slots"`
	Tickets []queueTicket `json:"tickets"`
}

func queuesDir() (string, error) {
	base, err := configBase()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, appName, "queues"), nil
}

func validQueueName(name string) error {
	if !queueNamePattern.MatchString(name) {
		return fmt.Errorf("queue name %q: use lowercase letters, digits and . _ : @ -, starting with a letter or digit, at most 80 characters", name)
	}
	return nil
}

// withQueueLock runs change under the queue's own short lock. Joining,
// sweeping and reading the line all happen under it, so a ticket is never
// seen between its creation and its owner's flock.
func withQueueLock(dir string, change func() error) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, queueLockFile), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	return change()
}

// liveTickets lists the queue's tickets in arrival order, sweeping those whose
// owner has died. It must run under withQueueLock. own, when given, is the
// caller's ticket path and is counted live without probing (its owner is the
// caller).
func liveTickets(dir, own string) ([]queueTicket, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var live []queueTicket
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), queueTicketPrefix) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if path != own && ticketAbandoned(path) {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var ticket queueTicket
		if json.Unmarshal(data, &ticket) != nil {
			continue
		}
		live = append(live, ticket)
	}
	sort.Slice(live, func(i, j int) bool { return live[i].Seq < live[j].Seq })
	return live, nil
}

// ticketAbandoned probes a ticket's lock: if it can be taken, nobody holds it,
// its owner is gone, and the ticket is removed while the probe still holds it.
// flock locks belong to the open file description, so the probe's own close
// never touches a live owner's lock.
func ticketAbandoned(path string) bool {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return true
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return false
	}
	_ = os.Remove(path)
	return true
}

func readQueueSlots(dir string) int {
	data, err := os.ReadFile(filepath.Join(dir, queueSlotsFile))
	if err != nil {
		return 1
	}
	slots, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || slots < 1 {
		return 1
	}
	return slots
}

// joinQueue takes a ticket at the back of the line. slots, when above zero,
// sets the queue's slot count, but only while nobody else is in it: changing
// the count under a running holder would let the line disagree with itself,
// so a different count asked of a busy queue is reported and not applied.
func joinQueue(name string, slots int, ticket queueTicket, notes io.Writer) (*queueMember, error) {
	if err := validQueueName(name); err != nil {
		return nil, err
	}
	root, err := queuesDir()
	if err != nil {
		return nil, err
	}
	member := &queueMember{name: name, dir: filepath.Join(root, name)}
	err = withQueueLock(member.dir, func() error {
		others, err := liveTickets(member.dir, "")
		if err != nil {
			return err
		}
		current := readQueueSlots(member.dir)
		if slots > 0 && slots != current {
			if len(others) == 0 {
				if err := os.WriteFile(filepath.Join(member.dir, queueSlotsFile), []byte(strconv.Itoa(slots)+"\n"), 0600); err != nil {
					return err
				}
			} else {
				fmt.Fprintf(notes, "queue %s: has %d slot(s) and is in use, so --slots %d is not applied\n", name, current, slots)
			}
		}
		next := int64(1)
		if data, err := os.ReadFile(filepath.Join(member.dir, queueNextFile)); err == nil {
			if parsed, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64); err == nil && parsed > 0 {
				next = parsed
			}
		}
		if err := os.WriteFile(filepath.Join(member.dir, queueNextFile), []byte(strconv.FormatInt(next+1, 10)+"\n"), 0600); err != nil {
			return err
		}
		member.seq = next
		member.path = filepath.Join(member.dir, fmt.Sprintf("%s%012d", queueTicketPrefix, next))
		file, err := os.OpenFile(member.path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil {
			return err
		}
		if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			file.Close()
			_ = os.Remove(member.path)
			return err
		}
		ticket.Seq = next
		data, err := json.Marshal(ticket)
		if err == nil {
			_, err = file.Write(data)
		}
		if err != nil {
			file.Close()
			_ = os.Remove(member.path)
			return err
		}
		member.ticket = file
		return nil
	})
	if err != nil {
		return nil, err
	}
	return member, nil
}

// standing reads the line from this member's point of view: how many live
// tickets are ahead of it, the slot count, and the tickets themselves.
func (m *queueMember) standing() (ahead int, standing queueStanding, err error) {
	err = withQueueLock(m.dir, func() error {
		tickets, err := liveTickets(m.dir, m.path)
		if err != nil {
			return err
		}
		standing = queueStanding{Name: m.name, Slots: readQueueSlots(m.dir), Tickets: tickets}
		for _, ticket := range tickets {
			if ticket.Seq < m.seq {
				ahead++
			}
		}
		return nil
	})
	return ahead, standing, err
}

// waitTurn blocks until the member may run: fewer live tickets ahead of it
// than the queue has slots. It reports its place when it changes, gives up
// after timeout (zero waits for ever), and never touches another ticket's
// holder.
func (m *queueMember) waitTurn(timeout time.Duration, notes io.Writer, now func() time.Time) error {
	started := now()
	reported := -1
	for {
		ahead, standing, err := m.standing()
		if err != nil {
			return err
		}
		if ahead < standing.Slots {
			if reported >= 0 {
				fmt.Fprintf(notes, "queue %s: your turn, after %s\n", m.name, now().Sub(started).Round(time.Second))
			}
			return nil
		}
		if ahead != reported {
			fmt.Fprintf(notes, "queue %s: waiting, %s in line (%d slot(s)); running: %s\n",
				m.name, ordinal(ahead-standing.Slots+1), standing.Slots, describeHolders(standing))
			reported = ahead
		}
		if timeout > 0 && now().Sub(started) >= timeout {
			return fmt.Errorf("queue %s: gave up after %s, %s in line; running: %s", m.name, timeout, ordinal(ahead-standing.Slots+1), describeHolders(standing))
		}
		time.Sleep(queuePoll)
	}
}

// leave removes the ticket and then releases its lock, in that order, so no
// prober ever sees an unlocked ticket that is still on disk and in the line.
func (m *queueMember) leave() {
	if m.ticket == nil {
		return
	}
	_ = os.Remove(m.path)
	_ = m.ticket.Close()
	m.ticket = nil
}

func describeHolders(standing queueStanding) string {
	var parts []string
	for index, ticket := range standing.Tickets {
		if index >= standing.Slots {
			break
		}
		parts = append(parts, fmt.Sprintf("pid %d `%s` since %s", ticket.PID, truncateCommand(ticket.Command), ticket.Since.Local().Format("15:04:05")))
	}
	if len(parts) == 0 {
		return "nobody"
	}
	return strings.Join(parts, "; ")
}

func truncateCommand(command string) string {
	if len(command) > 60 {
		return command[:57] + "..."
	}
	return command
}

func ordinal(n int) string {
	suffix := "th"
	if n%100 < 11 || n%100 > 13 {
		switch n % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return strconv.Itoa(n) + suffix
}

func queueCommand(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New(queueUsage)
	}
	switch args[0] {
	case "run":
		return queueRunCommand(args[1:], stderr)
	case "push":
		return queuePushCommand(args[1:], stdout, stderr)
	case "name":
		if len(args) != 3 || strings.HasPrefix(args[1], "-") || strings.HasPrefix(args[2], "-") {
			return errors.New(queueUsage)
		}
		name, err := pushQueueFor(nil, args[1], args[2])
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, name)
		return nil
	case "ls", "list":
		rest, asJSON := takeFlag(args[1:], "--json")
		if len(rest) > 1 {
			return errors.New(queueUsage)
		}
		name := ""
		if len(rest) == 1 {
			name = rest[0]
		}
		return queueList(name, asJSON, stdout)
	}
	return errors.New(queueUsage)
}

// splitAtDashes parses only what comes before `--`, so a queued command's own
// flags are never taken for the queue's.
func splitAtDashes(args []string) (own, command []string, found bool) {
	for index, arg := range args {
		if arg == "--" {
			return args[:index], args[index+1:], true
		}
	}
	return args, nil, false
}

func parseQueueTimeout(text string, has bool) (time.Duration, error) {
	if !has {
		return 0, nil
	}
	timeout, err := time.ParseDuration(text)
	if err != nil || timeout <= 0 {
		return 0, fmt.Errorf("--timeout %q: want a positive duration like 10m or 1h", text)
	}
	return timeout, nil
}

func queueRunCommand(args []string, stderr io.Writer) error {
	own, command, found := splitAtDashes(args)
	if !found || len(command) == 0 {
		return errors.New(queueUsage)
	}
	own, slotsText, hasSlots, err := takeValueFlag(own, "--slots")
	if err != nil {
		return err
	}
	own, timeoutText, hasTimeout, err := takeValueFlag(own, "--timeout")
	if err != nil {
		return err
	}
	if len(own) != 1 {
		return errors.New(queueUsage)
	}
	slots := 0
	if hasSlots {
		if slots, err = strconv.Atoi(slotsText); err != nil || slots < 1 {
			return fmt.Errorf("--slots %q: want a whole number, at least 1", slotsText)
		}
	}
	timeout, err := parseQueueTimeout(timeoutText, hasTimeout)
	if err != nil {
		return err
	}
	return runQueued(own[0], slots, timeout, stderr, func(member *queueMember, signals *signalForwarder) error {
		return runQueuedCommand(own[0], member, signals, command)
	})
}

// runQueued joins, waits, runs body while holding the slot, and leaves however
// body ends.
//
// Signals keep their default meaning while it waits: a Ctrl-C or a SIGTERM
// ends the wait by ending the process, and the kernel's release of the ticket's
// lock is what tells the line it left (the next look sweeps the ticket). Only
// once it is this caller's turn are signals forwarded to the work, so the work
// is stopped by them and the slot freed after it, not under it.
func runQueued(name string, slots int, timeout time.Duration, notes io.Writer, body func(*queueMember, *signalForwarder) error) error {
	if holdsQueue(name) {
		// Already inside a slot of this queue (a script that queues itself,
		// run by somebody who queued it): waiting again would wait on the
		// parent's own slot for ever. The parent's slot covers this.
		if err := validQueueName(name); err != nil {
			return err
		}
		signals := forwardSignals()
		defer signals.stop()
		return body(nil, signals)
	}
	folder, _ := os.Getwd()
	member, err := joinQueue(name, slots, queueTicket{
		PID:     os.Getpid(),
		Command: strings.Join(os.Args[1:], " "),
		Folder:  folder,
		Since:   time.Now(),
	}, notes)
	if err != nil {
		return err
	}
	defer member.leave()
	if err := member.waitTurn(timeout, notes, time.Now); err != nil {
		return err
	}
	signals := forwardSignals()
	defer signals.stop()
	return body(member, signals)
}

// runQueuedCommand runs one command holding the slot, with the ticket's file
// passed down so the slot stays held for as long as the command lives, and
// returns its exit status as kizuna's own.
func runQueuedCommand(name string, member *queueMember, signals *signalForwarder, command []string) error {
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = slotEnv(name)
	if member != nil {
		cmd.ExtraFiles = []*os.File{member.ticket}
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	signals.attach(cmd.Process)
	err := cmd.Wait()
	var exited *exec.ExitError
	if errors.As(err, &exited) {
		return exitStatus{code: exited.ExitCode()}
	}
	return err
}

func queueList(name string, asJSON bool, stdout io.Writer) error {
	root, err := queuesDir()
	if err != nil {
		return err
	}
	var names []string
	if name != "" {
		if err := validQueueName(name); err != nil {
			return err
		}
		names = []string{name}
	} else {
		entries, err := os.ReadDir(root)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for _, entry := range entries {
			if entry.IsDir() && validQueueName(entry.Name()) == nil {
				names = append(names, entry.Name())
			}
		}
	}
	standings, err := readStandings(root, names)
	if err != nil {
		return err
	}
	if asJSON {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(standings)
	}
	if len(standings) == 0 {
		fmt.Fprintln(stdout, "No queue has anyone in it.")
		return nil
	}
	table := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "QUEUE\tSLOTS\tPLACE\tPID\tSINCE\tFOLDER\tCOMMAND")
	for _, standing := range standings {
		for index, ticket := range standing.Tickets {
			place := "running"
			if index >= standing.Slots {
				place = "waiting " + ordinal(index+1-standing.Slots)
			}
			fmt.Fprintf(table, "%s\t%d\t%s\t%d\t%s\t%s\t%s\n", standing.Name, standing.Slots, place, ticket.PID,
				ticket.Since.Local().Format("15:04:05"), ticket.Folder, truncateCommand(ticket.Command))
		}
	}
	return table.Flush()
}

// readStandings reads each named queue, sweeping abandoned tickets, and keeps
// only the queues somebody is in.
func readStandings(root string, names []string) ([]queueStanding, error) {
	var standings []queueStanding
	for _, name := range names {
		dir := filepath.Join(root, name)
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			continue
		}
		var standing queueStanding
		err := withQueueLock(dir, func() error {
			tickets, err := liveTickets(dir, "")
			standing = queueStanding{Name: name, Slots: readQueueSlots(dir), Tickets: tickets}
			return err
		})
		if err != nil {
			return nil, err
		}
		if len(standing.Tickets) > 0 {
			standings = append(standings, standing)
		}
	}
	return standings, nil
}

// takeRepeatedFlag removes every `name value` pair from args, in order.
func takeRepeatedFlag(args []string, name string) ([]string, []string, error) {
	rest := make([]string, 0, len(args))
	var values []string
	for index := 0; index < len(args); index++ {
		if args[index] != name {
			rest = append(rest, args[index])
			continue
		}
		if index+1 >= len(args) {
			return nil, nil, fmt.Errorf("%s needs a value", name)
		}
		values = append(values, args[index+1])
		index++
	}
	return rest, values, nil
}

var queueNameUnsafe = regexp.MustCompile(`[^a-z0-9._-]+`)

// pushQueueName is the default queue for pushing one branch of one remote.
//
// It is keyed on the remote, not on the local checkout: what two pushes
// compete for is the branch where it lives, and two clones of one repository,
// or one clone pushing by name and another by URL, must wait in the same line.
// So `git@github.com:o/r.git`, `https://github.com/o/r.git` and `ssh://...`
// all name it by host, owner and repository, and a local path by its last two
// parts.
func pushQueueName(remoteURL, branch string) string {
	clean := func(text string) string {
		return strings.Trim(queueNameUnsafe.ReplaceAllString(strings.ToLower(text), "-"), "-")
	}
	name := "push:" + clean(remoteKey(remoteURL)) + "@" + clean(branch)
	if len(name) > 80 {
		name = name[:80]
	}
	return name
}

// pushQueueFor is pushQueueName for a remote as it is given on a command line:
// one given by name is resolved to its push URL; one given as a URL is that
// URL.
func pushQueueFor(configs []string, remote, branch string) (string, error) {
	if !strings.Contains(remote, "/") && !strings.Contains(remote, ":") {
		url, err := queueGit(configs, "remote", "get-url", "--push", remote)
		if err != nil {
			return "", err
		}
		remote = url
	}
	return pushQueueName(remote, branch), nil
}

// remoteKey reduces a remote URL to host/owner/repo, the part every spelling
// of one remote shares.
func remoteKey(remoteURL string) string {
	text := strings.TrimSpace(remoteURL)
	text = strings.TrimSuffix(strings.TrimSuffix(text, "/"), ".git")
	if index := strings.Index(text, "://"); index >= 0 {
		text = text[index+3:]
	} else if colon := strings.Index(text, ":"); colon > 0 && !strings.HasPrefix(text, "/") && !strings.Contains(text[:colon], "/") {
		// scp-like `user@host:owner/repo`.
		text = text[:colon] + "/" + text[colon+1:]
	}
	if at := strings.LastIndex(strings.SplitN(text, "/", 2)[0], "@"); at >= 0 {
		text = text[at+1:]
	}
	parts := strings.FieldsFunc(text, func(r rune) bool { return r == '/' })
	if len(parts) > 3 {
		parts = parts[len(parts)-3:]
	}
	if strings.HasPrefix(strings.TrimSpace(remoteURL), "/") || strings.HasPrefix(strings.TrimSpace(remoteURL), ".") {
		// A local path has no host; its last two parts are what name it.
		if len(parts) > 2 {
			parts = parts[len(parts)-2:]
		}
	}
	return strings.Join(parts, ".")
}

// gitCommand builds `git -c k=v ... args`, inheriting the terminal.
func gitCommand(configs []string, args ...string) *exec.Cmd {
	full := make([]string, 0, 2*len(configs)+len(args))
	for _, config := range configs {
		full = append(full, "-c", config)
	}
	cmd := exec.Command("git", append(full, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stderr, os.Stderr
	return cmd
}

func queueGit(configs []string, args ...string) (string, error) {
	cmd := gitCommand(configs, args...)
	cmd.Stdout = nil
	cmd.Stderr = nil
	out, err := cmd.Output()
	if err != nil {
		var exited *exec.ExitError
		if errors.As(err, &exited) && len(exited.Stderr) > 0 {
			return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(exited.Stderr)))
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// queuePushCommand pushes HEAD to one branch through that branch's queue.
//
// A lock around `git push` alone would not help: whoever waited behind a push
// is on the old head once it lands, and its own push is rejected after its
// gates have run. So the queued work is the whole sequence -- fetch the
// branch, rebase onto what landed, push -- and the pre-push gates, which run
// inside the push, check the rebased commits.
func queuePushCommand(args []string, stdout, stderr io.Writer) error {
	own, configs, err := takeRepeatedFlag(args, "-c")
	if err != nil {
		return err
	}
	own, queueName, hasQueue, err := takeValueFlag(own, "--queue")
	if err != nil {
		return err
	}
	own, timeoutText, hasTimeout, err := takeValueFlag(own, "--timeout")
	if err != nil {
		return err
	}
	if len(own) != 2 || strings.HasPrefix(own[0], "-") || strings.HasPrefix(own[1], "-") {
		return errors.New(queueUsage)
	}
	remote, branch := own[0], own[1]
	timeout, err := parseQueueTimeout(timeoutText, hasTimeout)
	if err != nil {
		return err
	}
	if !hasQueue {
		if queueName, err = pushQueueFor(configs, remote, branch); err != nil {
			return err
		}
	}
	// Checked before queueing: a rebase cannot start over uncommitted changes,
	// and finding that out after a long wait would waste the wait.
	if dirty, err := queueGit(nil, "status", "--porcelain", "--untracked-files=no"); err != nil {
		return err
	} else if dirty != "" {
		return errors.New("the working tree has uncommitted changes, which a rebase cannot start over; commit or stash them, or push from a clean worktree")
	}
	return runQueued(queueName, 0, timeout, stderr, func(member *queueMember, signals *signalForwarder) error {
		fetch := gitCommand(configs, "fetch", remote, branch)
		if err := fetch.Run(); err != nil {
			return fmt.Errorf("git fetch %s %s: %w", remote, branch, err)
		}
		landed, err := queueGit(nil, "rev-parse", "FETCH_HEAD")
		if err != nil {
			return err
		}
		if err := exec.Command("git", "merge-base", "--is-ancestor", landed, "HEAD").Run(); err != nil {
			fmt.Fprintf(stderr, "queue %s: %s moved since this branch's base; rebasing onto %s\n", queueName, branch, shortSHA(landed))
			if err := gitCommand(nil, "rebase", landed).Run(); err != nil {
				conflicted, _ := queueGit(nil, "diff", "--name-only", "--diff-filter=U")
				_ = exec.Command("git", "rebase", "--abort").Run()
				if conflicted != "" {
					return fmt.Errorf("rebasing onto %s/%s conflicts in:\n  %s\nthe rebase was aborted and nothing was pushed; resolve it and push again",
						remote, branch, strings.ReplaceAll(conflicted, "\n", "\n  "))
				}
				return fmt.Errorf("rebasing onto %s/%s failed: %w; nothing was pushed", remote, branch, err)
			}
		}
		push := gitCommand(configs, "push", remote, "HEAD:"+branch)
		push.Stdout = stdout
		push.Env = slotEnv(queueName)
		if member != nil {
			push.ExtraFiles = []*os.File{member.ticket}
		}
		if err := push.Start(); err != nil {
			return err
		}
		signals.attach(push.Process)
		err = push.Wait()
		var exited *exec.ExitError
		if errors.As(err, &exited) {
			return exitStatus{code: exited.ExitCode(), err: fmt.Errorf("git push %s HEAD:%s failed", remote, branch)}
		}
		return err
	})
}

func shortSHA(sha string) string {
	if len(sha) > 9 {
		return sha[:9]
	}
	return sha
}

// allQueueStandings reads every queue somebody is in.
func allQueueStandings() ([]queueStanding, error) {
	root, err := queuesDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() && validQueueName(entry.Name()) == nil {
			names = append(names, entry.Name())
		}
	}
	return readStandings(root, names)
}

// annotatePeerQueues credits each live ticket to the nearest agent instance up
// its process chain, as describeAntigravityInstances credits a held
// conversation, so `kizuna peers` can say who is waiting for what.
func annotatePeerQueues(peers []peer, standings []queueStanding, parent func(int) (int, bool)) {
	byPID := map[int]int{}
	for index, p := range peers {
		if p.PID > 0 {
			byPID[p.PID] = index
		}
	}
	for _, standing := range standings {
		for place, ticket := range standing.Tickets {
			label := "running " + standing.Name
			if place >= standing.Slots {
				label = fmt.Sprintf("waiting %s (%s)", standing.Name, ordinal(place-standing.Slots+1))
			}
			for current, steps := ticket.PID, 0; current > 0 && steps < 64; steps++ {
				if index, ok := byPID[current]; ok {
					if peers[index].Queue == "" {
						peers[index].Queue = label
					} else {
						peers[index].Queue += "; " + label
					}
					break
				}
				next, ok := parent(current)
				if !ok {
					break
				}
				current = next
			}
		}
	}
}

// heldQueues is what this process's environment says it already holds.
func heldQueues() []string {
	var held []string
	for _, name := range strings.Split(os.Getenv(queuesHeldEnv), ",") {
		if name = strings.TrimSpace(name); name != "" {
			held = append(held, name)
		}
	}
	return held
}

func holdsQueue(name string) bool {
	for _, held := range heldQueues() {
		if held == name {
			return true
		}
	}
	return false
}

// slotEnv is the environment a command run in a slot of name gets: its own,
// plus name added to KIZUNA_QUEUES, so a `kizuna queue run` of the same queue
// inside it runs at once instead of waiting on the slot its parent holds.
func slotEnv(name string) []string {
	held := heldQueues()
	if !holdsQueue(name) {
		held = append(held, name)
	}
	env := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, queuesHeldEnv+"=") {
			env = append(env, entry)
		}
	}
	return append(env, queuesHeldEnv+"="+strings.Join(held, ","))
}
