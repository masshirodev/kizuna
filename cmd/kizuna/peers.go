package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// Agents finding each other. Claude Code's own peer messaging only sees the
// sessions under one CLAUDE_CONFIG_DIR, which kizuna gives each profile on
// purpose, and the other providers have none at all. The launcher is the one
// process that sees every profile, so it keeps the directory: `kizuna peers` lists
// every live instance with the repository and checkout it is working in, and
// `kizuna send` (inbox.go) leaves one of them a message. doc/agent-messaging.md is
// the account.

// peer is one live instance as another agent needs to see it: where it works,
// what it is doing, and how to reach it.
type peer struct {
	// ID addresses the instance: "<profile>/<run-dir>" for a concurrent
	// instance, the profile name for one holding its profile's exclusive lock.
	ID       string `json:"id"`
	Profile  string `json:"profile"`
	Provider string `json:"provider"`
	PID      int    `json:"pid"`
	// Folder is where the instance is working now (workfolder.go), which is
	// what Repo and the rest describe. LaunchFolder is where it was started,
	// given only when the two differ: restore and hijack reopen from there.
	// FolderInferred says Folder was read off the instance's recent tool
	// calls because its working directory is in no repository.
	Folder         string `json:"folder,omitempty"`
	LaunchFolder   string `json:"launch_folder,omitempty"`
	FolderInferred bool   `json:"folder_inferred,omitempty"`
	// Repo is the repository's name, and RepoRoot its main checkout. A
	// worktree reports the same pair as its main checkout, which is what lets
	// "whoever is in ranma" find an agent in either.
	Repo     string `json:"repo,omitempty"`
	RepoRoot string `json:"repo_root,omitempty"`
	Worktree bool   `json:"worktree,omitempty"`
	Branch   string `json:"branch,omitempty"`
	// State is "busy", "idle" or "waiting" where the provider says so, empty
	// otherwise. A waiting one is stuck at a prompt in its own terminal, which
	// Prompt names ("permission prompt").
	State  string `json:"state,omitempty"`
	Prompt string `json:"prompt,omitempty"`
	// Queue is the kizuna queue the instance is waiting in or holding a slot
	// of, through a `kizuna queue` command it started: "waiting push:x@main
	// (1st)" or "running heavy" (queue.go). Empty when it is in none.
	Queue string `json:"queue,omitempty"`
	// Headless is a run nobody types into (`claude -p`, `codex exec`,
	// `opencode run`): it has no prompt to nudge, and ends by itself.
	Headless bool   `json:"headless,omitempty"`
	Session  string `json:"session,omitempty"`
	Title    string `json:"title,omitempty"`
	// Goal is the one line the agent wrote about what it is working for
	// (goal.go), empty until it does.
	Goal string `json:"goal,omitempty"`
	// LastTool and LastMessage are what the agent is doing: its newest tool
	// call in a line (`Bash: Run the tests`) and the newest text it wrote,
	// capped. Read off a Claude session's transcript; empty for providers
	// kizuna reads no transcript of. doc/agent-messaging.md, "What an agent
	// is doing".
	LastTool    string `json:"last_tool,omitempty"`
	LastMessage string `json:"last_message,omitempty"`
	// Name is Claude Code's slug for the session (`ranma-18`), the handle its
	// own peer messaging uses.
	Name    string    `json:"name,omitempty"`
	Started time.Time `json:"started,omitempty"`
	// Pane is the ranma pane the instance runs in; TmuxSocket the private tmux
	// server its status bar wraps it in. Either is where text can be typed.
	Pane       string `json:"pane,omitempty"`
	TmuxSocket string `json:"tmux_socket,omitempty"`
	// Delivery says how a message reaches the agent: "mod" (its
	// kizuna-inbox mod is alive and wakes it when idle, besides the hooks),
	// "hooks" (read at its next tool call or turn end), "mcp" (it can read
	// its inbox when it looks), or empty (only by typing into its pane, or a
	// human).
	Delivery string `json:"delivery,omitempty"`
	Unread   int    `json:"unread,omitempty"`
	// Delivered is the last message the instance was handed (inbox.go,
	// lastDelivered): a hook gives it to the agent as context nobody sees,
	// so this is how a pane can say that mail arrived.
	Delivered *delivery `json:"delivered,omitempty"`
	// Self marks the instance asking.
	Self bool `json:"self,omitempty"`
	// Role is "lead" for an instance whose agent launched others still
	// running, "worker" for one launched by another instance's agent, and
	// empty for one nobody launched and that launched nobody. Lead names the
	// launcher and Workers the instances it launched, so mail for the work
	// goes to the lead instead of to a worker in one of its worktrees.
	Role    string   `json:"role,omitempty"`
	Lead    string   `json:"lead,omitempty"`
	Workers []string `json:"workers,omitempty"`

	lockDir     string
	ranmaSocket string
	activity    transcriptActivity
	// leadRunning is whether Lead is still live; a worker whose lead has
	// exited is nobody's to redirect to.
	leadRunning bool
}

// collectPeers describes every live instance across every profile. It asks
// `claude agents` once per Claude profile with something running and git
// once per folder, so it is a command's work, not a TUI tick's.
func collectPeers(cfg Config) []peer {
	self := selfInstanceDir(cfg)
	var peers []peer
	gitCache := map[string]gitCheckout{}
	for _, profile := range cfg.Profiles {
		instances, err := activeProfileInstances(profile)
		if err != nil || len(instances) == 0 {
			continue
		}
		delivery := messagingDelivery(profile)
		for _, instance := range describeInstances(profile, instances) {
			p := peer{
				ID:        instanceID(profile, instance.lockDir),
				Profile:   profile.Name,
				Provider:  profile.Provider,
				PID:       instance.pid,
				Folder:    instance.folder,
				State:     instance.session.status,
				Prompt:    instance.session.prompt,
				Session:   instance.session.id,
				Title:     instance.session.title,
				Name:      instance.session.name,
				Started:   instance.started,
				Headless:  instance.headless,
				Delivery:  delivery,
				Unread:    len(inboxMessages(instance.lockDir)),
				Delivered: lastDelivered(instance.lockDir),
				Self:      self != "" && filepath.Clean(self) == filepath.Clean(instance.lockDir),
				lockDir:   instance.lockDir,
			}
			if delivery == "hooks" && modAlive(instance.lockDir, time.Now()) {
				p.Delivery = "mod"
			}
			p.Goal = readGoal(instance.lockDir, p.Session)
			meta := readInstanceMeta(instance.lockDir)
			p.Pane, p.ranmaSocket = meta.RanmaPane, meta.RanmaSocket
			p.Lead = meta.Lead
			if p.Pane == "" {
				// Instances launched before the pane was recorded: the
				// launcher's own environment still says where it runs.
				p.Pane, p.ranmaSocket = launcherRanmaPane(instance.lockDir)
			}
			if profile.Indicator == tmuxIndicator {
				p.TmuxSocket = tmuxSocketPath(instance.lockDir)
			}
			place, activity := instanceWorkPlace(profile, instance, func(folder string) gitCheckout {
				checkout, seen := gitCache[folder]
				if !seen {
					checkout = readGitCheckout(folder)
					gitCache[folder] = checkout
				}
				return checkout
			})
			p.LastTool, p.LastMessage = activity.lastTool, activity.lastMessage
			p.activity = activity
			if place.folder != "" {
				p.Folder, p.FolderInferred = place.folder, place.inferred
				if filepath.Clean(place.folder) != filepath.Clean(instance.folder) {
					p.LaunchFolder = instance.folder
				}
				checkout := place.checkout
				p.Repo, p.RepoRoot, p.Worktree, p.Branch = checkout.repo, checkout.root, checkout.worktree, checkout.branch
			}
			peers = append(peers, p)
		}
	}
	linkLeads(peers)
	if standings, err := allQueueStandings(); err == nil {
		annotatePeerQueues(peers, standings, parentPID)
	}
	sort.SliceStable(peers, func(i, j int) bool {
		if peers[i].Repo != peers[j].Repo {
			return peers[i].Repo < peers[j].Repo
		}
		return peers[i].ID < peers[j].ID
	})
	return peers
}

// instanceWorkPlace says where an instance is working, and what its
// transcript says it is doing. A Claude session's transcript says where it
// has moved to since launch; the other providers record nothing kizuna reads
// yet, stay at their launch folder, and say nothing of what they do.
func instanceWorkPlace(profile Profile, instance profileInstance, lookup func(string) gitCheckout) (workPlace, transcriptActivity) {
	if profile.Provider == "claude" {
		if path := liveClaudeTranscript(profile, instance.session.id); path != "" {
			activity := readTranscriptActivity(path)
			activity.path = path
			cwd := activity.cwd
			if cwd == "" {
				cwd = instance.folder
			}
			return resolveWorkPlace(cwd, activity.hints, lookup), activity
		}
	}
	return resolveWorkPlace(instance.folder, nil, lookup), transcriptActivity{}
}

// linkLeads fills in each instance's role from the leads recorded at launch.
// A lead that has exited still names its worker's origin, but has no row of
// its own to point at.
func linkLeads(peers []peer) {
	index := map[string]int{}
	for i, p := range peers {
		index[p.ID] = i
	}
	for i := range peers {
		if peers[i].Lead == "" {
			continue
		}
		peers[i].Role = "worker"
		if lead, live := index[peers[i].Lead]; live && lead != i {
			peers[i].leadRunning = true
			peers[lead].Workers = append(peers[lead].Workers, peers[i].ID)
		}
	}
	for i := range peers {
		if len(peers[i].Workers) > 0 && peers[i].Role == "" {
			peers[i].Role = "lead"
		}
	}
}

// instanceID names an instance by the directory that holds its lock, which is
// also where its inbox lives.
func instanceID(profile Profile, lockDir string) string {
	if filepath.Base(filepath.Dir(lockDir)) == instancesDirectory {
		return profile.Name + "/" + filepath.Base(lockDir)
	}
	return profile.Name
}

// launcherRanmaPane reads RANMA_PANE out of the launcher's environment, for an
// instance whose meta predates recording it. Linux only, and best effort.
func launcherRanmaPane(lockDir string) (string, string) {
	pids, err := profileLockPIDs(filepath.Join(lockDir, ".active.lock"))
	if err != nil {
		return "", ""
	}
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pids[0]), "environ"))
	if err != nil {
		return "", ""
	}
	env := strings.Split(string(data), "\x00")
	if !insideRanma(env) {
		return "", ""
	}
	return envValue(env, ranmaPaneEnv), envValue(env, ranmaSocketEnv)
}

type gitCheckout struct {
	// top is the checkout's own top level, root the repository's main
	// checkout; they differ in a worktree.
	repo, top, root, branch string
	worktree                bool
}

// gitLookupTimeout bounds each git call, so a folder on a hung mount cannot
// stall the listing.
const gitLookupTimeout = 2 * time.Second

// readGitCheckout says which repository a folder belongs to and whether it is
// that repository's main checkout. The common dir is shared by every worktree
// of one repository, so its parent is the main checkout whichever worktree
// asks. A folder outside any repository returns the zero value.
func readGitCheckout(folder string) gitCheckout {
	ctx, cancel := context.WithTimeout(context.Background(), gitLookupTimeout)
	defer cancel()
	output, err := exec.CommandContext(ctx, "git", "-C", folder, "rev-parse",
		"--path-format=absolute", "--show-toplevel", "--git-common-dir", "--abbrev-ref", "HEAD").Output()
	if err != nil {
		return gitCheckout{}
	}
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	if len(lines) < 3 {
		return gitCheckout{}
	}
	top, common, branch := lines[0], lines[1], lines[2]
	root := top
	if filepath.Base(common) == ".git" {
		root = filepath.Dir(common)
	}
	if branch == "HEAD" {
		branch = "detached"
	}
	return gitCheckout{
		repo:     filepath.Base(root),
		top:      top,
		root:     root,
		branch:   branch,
		worktree: filepath.Clean(top) != filepath.Clean(root),
	}
}

func peersCommand(cfg Config, args []string, stdout io.Writer) error {
	rest, asJSON := takeFlag(args, "--json")
	if len(rest) > 1 {
		return errors.New("usage: kizuna peers [--json] [repo]")
	}
	peers := collectPeers(cfg)
	if len(rest) == 1 {
		peers = peersInRepo(peers, rest[0])
	}
	if asJSON {
		if peers == nil {
			peers = []peer{}
		}
		data, err := json.MarshalIndent(peers, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, string(data))
		return err
	}
	if len(peers) == 0 {
		fmt.Fprintln(stdout, "no agents running")
		return nil
	}
	writer := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(writer, "ID\tROLE\tPROVIDER\tWHERE\tBRANCH\tSTATE\tPANE\tMAIL\tTITLE")
	for _, p := range peers {
		id := p.ID
		if p.Self {
			id += " (you)"
		}
		state := dash(p.State)
		if p.Headless {
			state = "headless"
		}
		if p.Queue != "" {
			state += ", " + p.Queue
		}
		fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			id, dash(p.roleLabel()), p.Provider, p.where(), dash(p.Branch), state, dash(p.paneLabel()), p.mailLabel(), p.Title)
	}
	return writer.Flush()
}

// peersInRepo keeps the instances working in a repository, named either by
// its name or by any folder inside it.
func peersInRepo(peers []peer, repo string) []peer {
	var kept []peer
	for _, p := range peers {
		if p.Repo == repo || (p.RepoRoot != "" && pathInside(repo, p.RepoRoot)) || p.Folder == repo || (p.LaunchFolder != "" && p.LaunchFolder == repo) {
			kept = append(kept, p)
		}
	}
	return kept
}

func (p peer) where() string {
	var checkout string
	switch {
	case p.Repo == "":
		return dash(p.Folder)
	case p.Worktree:
		checkout = "worktree " + filepath.Base(p.Folder)
	default:
		checkout = "main checkout"
	}
	// An inferred place is a reading of the agent's tool calls, not a fact
	// the session records, and the reader should know which it is.
	if p.FolderInferred {
		checkout += ", inferred"
	}
	return p.Repo + " (" + checkout + ")"
}

// roleLabel says who answers to whom. A worker of a worker is a lead too, and
// says both, since its own workers answer to it.
func (p peer) roleLabel() string {
	var parts []string
	if p.Lead != "" {
		label := "worker of " + p.Lead
		if !p.leadRunning {
			label += " (ended)"
		}
		parts = append(parts, label)
	}
	if len(p.Workers) > 0 {
		parts = append(parts, fmt.Sprintf("lead of %d", len(p.Workers)))
	}
	return strings.Join(parts, ", ")
}

func (p peer) paneLabel() string {
	switch {
	case p.Pane != "":
		return "ranma " + p.Pane
	case p.TmuxSocket != "":
		return "tmux"
	}
	return ""
}

func (p peer) mailLabel() string {
	label := dash(p.Delivery)
	if p.Unread > 0 {
		label += fmt.Sprintf(" (%d unread)", p.Unread)
	}
	return label
}

func dash(value string) string {
	if value == "" {
		return "—"
	}
	return value
}

// resolvePeer finds the one instance a target names: its id, its profile when
// that profile has exactly one instance running, or Claude Code's slug for the
// session. An ambiguous name is refused with the ids it could mean, because a
// message delivered to the wrong agent is acted on by the wrong agent.
func resolvePeer(peers []peer, target string) (peer, error) {
	for _, p := range peers {
		if p.ID == target {
			return p, nil
		}
	}
	var matches []peer
	for _, p := range peers {
		if p.Profile == target || (p.Name != "" && p.Name == target) {
			matches = append(matches, p)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return peer{}, fmt.Errorf("no running agent is called %q; `kizuna peers` lists them", target)
	}
	ids := make([]string, len(matches))
	for index, p := range matches {
		ids[index] = p.ID
	}
	return peer{}, fmt.Errorf("%q could mean %s; name one by its id", target, strings.Join(ids, ", "))
}
