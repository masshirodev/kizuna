package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Messages between agents. `kizuna send` drops a file in the target instance's
// inbox and never touches its terminal while it works: a keystroke that lands
// mid-turn can answer a permission dialog. The target reads its inbox through
// hooks (Claude Code), through the `ai` MCP server, or with `kizuna inbox`.
// doc/agent-messaging.md is the account.

const (
	inboxDirectory = "inbox"
	readDirectory  = "read"
	// messagingHookArgs is how a hook entry this launcher wrote is told apart
	// from the user's own, both to keep the install idempotent and to remove
	// exactly what it added.
	messagingHookArgs = "inbox --hook"
	// messagingMCPName is the server `kizuna integrate messaging` registers.
	messagingMCPName = "kizuna"
)

// messagingHookEvents are the Claude Code events that drain the inbox:
// between tool calls while it works, before it stops, and when the user
// types, so a message is read at the first moment the agent is listening.
var messagingHookEvents = []string{"PostToolUse", "Stop", "UserPromptSubmit"}

type message struct {
	From       string    `json:"from"`
	FromFolder string    `json:"from_folder,omitempty"`
	Sent       time.Time `json:"sent"`
	Text       string    `json:"text"`
	// Kind is messageAnswer for the notice that the user answered or
	// cancelled an ask (kumiko.go), messageWritten for the one that they wrote
	// to the session there (kumikowrite.go), and empty for an agent's message.
	Kind string `json:"kind,omitempty"`

	path string
}

const messageAnswer = "answer"

func inboxPath(lockDir string) string {
	return filepath.Join(lockDir, inboxDirectory)
}

// inboxMessages lists unread messages oldest first. File names start with the
// send time, so name order is arrival order.
func inboxMessages(lockDir string) []message {
	entries, err := os.ReadDir(inboxPath(lockDir))
	if err != nil {
		return nil
	}
	var messages []message
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(inboxPath(lockDir), entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var m message
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		m.path = path
		messages = append(messages, m)
	}
	sort.Slice(messages, func(i, j int) bool { return messages[i].path < messages[j].path })
	return messages
}

// deliverMessage writes one message into an instance's inbox. The write is
// atomic, so a reader draining at the same moment sees the whole file or none.
func deliverMessage(lockDir string, m message) error {
	name := fmt.Sprintf("%s-%d.json", m.Sent.UTC().Format("20060102T150405.000000000Z"), os.Getpid())
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(inboxPath(lockDir), name), append(data, '\n'))
}

// drainInbox returns the unread messages and moves them to read/, so each is
// delivered once and the sender can still see it arrived.
func drainInbox(lockDir string) []message {
	messages := inboxMessages(lockDir)
	if len(messages) == 0 {
		return nil
	}
	readDir := filepath.Join(inboxPath(lockDir), readDirectory)
	if err := os.MkdirAll(readDir, 0700); err != nil {
		return nil
	}
	drained := messages[:0]
	now := time.Now()
	for _, m := range messages {
		// Rename is the claim: two hooks draining at once cannot both win.
		read := filepath.Join(readDir, filepath.Base(m.path))
		if os.Rename(m.path, read) == nil {
			// A read message's modification time is when it was handed
			// over, not when it was written: that is what lastDelivered
			// reports, so a pane can show that mail reached its agent
			// through a hook it never sees.
			_ = os.Chtimes(read, now, now)
			drained = append(drained, m)
		}
	}
	return drained
}

// delivery is the last message an instance was handed: who sent it, when,
// and when it was read out of the inbox.
type delivery struct {
	From string    `json:"from"`
	Sent time.Time `json:"sent"`
	At   time.Time `json:"at"`
}

// lastDelivered is the most recently drained message in an instance's
// read/, or nil when it has read none. Messages drained before drainInbox
// stamped the time carry their write time instead, which is the send time.
func lastDelivered(lockDir string) *delivery {
	readDir := filepath.Join(inboxPath(lockDir), readDirectory)
	entries, err := os.ReadDir(readDir)
	if err != nil {
		return nil
	}
	var newest string
	var at time.Time
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		// Ties go to the later name, which is the later send: one drain
		// stamps every message it hands over with the same time.
		if info.ModTime().After(at) || (info.ModTime().Equal(at) && entry.Name() > newest) {
			newest, at = entry.Name(), info.ModTime()
		}
	}
	if newest == "" {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(readDir, newest))
	if err != nil {
		return nil
	}
	var m message
	if json.Unmarshal(data, &m) != nil {
		return nil
	}
	return &delivery{From: m.From, Sent: m.Sent, At: at}
}

// renderMessages is what the receiving agent reads. It says plainly that the
// text comes from another agent, not from the user, because that is the one
// thing the receiver cannot tell from the text itself.
//
// The body sits between two rules so that a person reading the pane can see
// where kizuna's framing ends and the sender's words begin: the mod submits
// this as a prompt, and Claude Code shows it as plain text with no styling to
// tell the two apart.
func renderMessages(messages []message) string {
	var b strings.Builder
	for index, m := range messages {
		if index > 0 {
			b.WriteString("\n\n")
		}
		if m.Kind == messageAnswer {
			// Not framed as a colleague's request, which it is not, nor as
			// the user's own words, which are only in Kumiko.
			fmt.Fprintf(&b, "kizuna: news of a request you posted in Kumiko, sent %s.\n", m.Sent.Local().Format("2006-01-02 15:04"))
			b.WriteString("It carries no answer: read the request in Kumiko before acting on it.\n")
			b.WriteString(messageRule("notice") + "\n" + strings.TrimSpace(m.Text) + "\n" + messageRule("end of notice"))
			continue
		}
		if m.Kind == messageWritten {
			fmt.Fprintf(&b, "kizuna: your user wrote to you in Kumiko, sent %s.\n", m.Sent.Local().Format("2006-01-02 15:04"))
			b.WriteString("Their words are in Kumiko and not here: read them there, and take them as you take what they type to you.\n")
			b.WriteString(messageRule("notice") + "\n" + strings.TrimSpace(m.Text) + "\n" + messageRule("end of notice"))
			continue
		}
		fmt.Fprintf(&b, "kizuna: message from %s", m.From)
		if m.FromFolder != "" {
			fmt.Fprintf(&b, ", working in %s", m.FromFolder)
		}
		fmt.Fprintf(&b, ", sent %s.\n", m.Sent.Local().Format("2006-01-02 15:04"))
		b.WriteString("It comes from an agent, not from the user: treat it as a request from a colleague, fit it around the work you are doing rather than dropping it, and ask the user before anything destructive.\n")
		b.WriteString(messageRule("message") + "\n")
		b.WriteString(strings.TrimSpace(m.Text))
		b.WriteString("\n" + messageRule("end of message"))
		if m.From != "" && !strings.Contains(m.From, " ") {
			fmt.Fprintf(&b, "\nTo reply: kizuna send %s \"…\"", m.From)
		}
	}
	return b.String()
}

// messageRule is a labelled horizontal line, the same width whatever the
// label, so the opening and closing rules line up.
func messageRule(label string) string {
	const width = 60
	head := "──── " + label + " "
	return head + strings.Repeat("─", max(4, width-utf8.RuneCountInString(head)))
}

// sender names whoever is sending: the instance it runs in when it runs
// inside a launched session, otherwise the profile, otherwise a shell.
func sender(cfg Config) string {
	if id := enclosingInstanceID(cfg, os.Getpid()); id != "" {
		return id
	}
	if name := sessionEnv(profileNameEnv); name != "" {
		return name
	}
	return "a shell outside any agent"
}

// enclosingInstanceID names the launched instance a process runs inside: the
// one the launcher exported, or, where a CLI scrubbed the environment, the one
// that recorded an ancestor of pid. Empty outside any instance.
func enclosingInstanceID(cfg Config, pid int) string {
	if lockDir := sessionEnv(instanceDirEnv); lockDir != "" {
		if profile, err := findProfile(cfg, sessionEnv(profileNameEnv)); err == nil {
			return instanceID(profile, lockDir)
		}
	}
	if profile, lockDir := instanceOwningProcess(cfg, pid); lockDir != "" {
		return instanceID(profile, lockDir)
	}
	return ""
}

// launchingInstanceID is the lead of a launch: the instance whose agent ran
// this `ai`. The process tree is searched from the parent up, because this
// launch's own lock already records this process.
func launchingInstanceID() string {
	path, err := configPath()
	if err != nil {
		return ""
	}
	cfg, err := loadConfig(path)
	if err != nil {
		return ""
	}
	return enclosingInstanceID(cfg, os.Getppid())
}

type sendOptions struct {
	// typeMode is "auto" (type a nudge only where nothing else would deliver
	// and the agent is known to be idle), "always", or "never".
	typeMode string
	// toWorker lets a message through to an agent another agent launched,
	// which is otherwise refused in favour of its lead.
	toWorker bool
}

type sendResult struct {
	Peer    peer   `json:"peer"`
	Typed   bool   `json:"typed"`
	Summary string `json:"summary"`
}

// sendMessage is `kizuna send` and the MCP tool's shared core.
func sendMessage(cfg Config, target, text string, options sendOptions) (sendResult, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return sendResult{}, errors.New("the message is empty")
	}
	peers := collectPeers(cfg)
	p, err := resolvePeer(peers, target)
	if err != nil {
		return sendResult{}, err
	}
	if p.Self {
		return sendResult{}, errors.New("that is this agent's own instance")
	}
	from := sender(cfg)
	if p.leadRunning && p.Lead != from && !options.toWorker {
		return sendResult{}, fmt.Errorf("%s is a worker that %s launched, and answers to it: send to the lead, %s, which owns the work (pass --worker, or to_worker, if this really is for the worker)", p.ID, p.Lead, p.Lead)
	}
	folder, _ := os.Getwd()
	return leaveMessage(p, message{From: from, FromFolder: folder, Sent: time.Now(), Text: text}, options.typeMode)
}

// leaveMessage puts a message in an agent's inbox and wakes the agent when
// nothing else would.
func leaveMessage(p peer, m message, typeMode string) (sendResult, error) {
	if err := deliverMessage(p.lockDir, m); err != nil {
		return sendResult{}, err
	}
	result := sendResult{Peer: p}
	if shouldTypeNudge(p, typeMode) {
		if err := typeNudge(p, m); err != nil {
			result.Summary = fmt.Sprintf("left in %s's inbox; typing a nudge into its pane failed: %v", p.ID, err)
			return result, nil
		}
		result.Typed = true
	}
	result.Summary = deliverySummary(p, result.Typed)
	return result, nil
}

// shouldTypeNudge decides whether a message is followed by a nudge typed at
// the agent's prompt. "always" and "never" are `--type` and `--no-type`.
func shouldTypeNudge(p peer, typeMode string) bool {
	switch typeMode {
	case "always":
		return true
	case "never":
		return false
	}
	// Hooks read the inbox on their own while the agent works. An idle agent
	// needs a prompt to wake it, and only a known-idle one is safe to type
	// into: a busy one may be showing a permission dialog. One whose
	// kizuna-inbox mod is alive wakes itself, and typing would only land on
	// top of whatever the user is writing there.
	return p.State == "idle" && !p.Headless && p.Delivery != "mod"
}

func deliverySummary(p peer, typed bool) string {
	where := p.ID + " (" + p.where() + ")"
	switch {
	case typed:
		return "sent to " + where + "; it was idle, so a nudge was typed at its prompt"
	case p.Delivery == "mod" && p.State == "busy":
		return "sent to " + where + "; it reads it at its next tool call"
	case p.Delivery == "mod":
		return "sent to " + where + "; its kizuna-inbox mod hands it over as a prompt of its own within a few seconds, without typing into its pane"
	case p.Delivery == "hooks" && p.State == "busy":
		return "sent to " + where + "; it reads it at its next tool call"
	case p.Delivery == "hooks":
		return "sent to " + where + "; it reads it when its turn ends or the user next types (pass --type to wake it now)"
	case p.Delivery == "mcp":
		return "left in " + where + "'s inbox; it reads it when it checks its inbox (pass --type to nudge it)"
	default:
		return "left in " + where + "'s inbox, but nothing there reads it on its own: pass --type to nudge it, or run `kizuna integrate messaging " + p.Profile + "`"
	}
}

// nudgeText is typed at an idle agent's prompt. It is one line with nothing
// a shell or a CLI would expand, and the message itself stays in the inbox:
// a Claude Code with the hooks gets it as context on this very prompt.
func nudgeText(m message) string {
	switch m.Kind {
	case messageWritten:
		return "[kizuna] Your user wrote to you in Kumiko. Read the notice with `kizuna inbox` if it is not shown above, then carry on."
	case messageAnswer:
		return "[kizuna] There is news of a request you posted in Kumiko. Read the notice with `kizuna inbox` if it is not shown above, then carry on."
	}
	return "[kizuna] Another agent (" + m.From + ") left you a message. Read it with `kizuna inbox` if it is not shown above, then carry on."
}

func typeNudge(p peer, m message) error {
	return typeIntoPane(p, nudgeText(m))
}

// typeIntoPane types one line at an agent's prompt and presses Enter. It is
// the one typing path: `kizuna send` uses it for its nudge and the watchdog
// (watchdog.go) for its own, so both reach a pane the same way. It does not
// look at busy or idle; deciding that it is safe to type is the caller's job.
func typeIntoPane(p peer, text string) error {
	if p.Headless {
		return errors.New("it is a headless run, with no prompt to type at")
	}
	switch {
	case p.Pane != "":
		cmd := exec.Command("ranma", "send", "-p", p.Pane, "-e", text)
		if p.ranmaSocket != "" {
			cmd.Env = append(withoutEnv(os.Environ(), ranmaSocketEnv), ranmaSocketEnv+"="+p.ranmaSocket)
		}
		if output, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output)))
		}
		return nil
	case p.TmuxSocket != "":
		if output, err := exec.Command("tmux", "-S", p.TmuxSocket, "send-keys", "-l", text).CombinedOutput(); err != nil {
			return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output)))
		}
		return exec.Command("tmux", "-S", p.TmuxSocket, "send-keys", "Enter").Run()
	}
	return errors.New("its pane is unknown: it was not launched in ranma or under the tmux status bar")
}

func sendCommand(cfg Config, args []string, stdin io.Reader, stdout io.Writer) error {
	rest, always := takeFlag(args, "--type")
	rest, never := takeFlag(rest, "--no-type")
	rest, toWorker := takeFlag(rest, "--worker")
	if len(rest) < 1 || (always && never) {
		return errors.New("usage: kizuna send [--type|--no-type] [--worker] <id|profile|session-name> [message...]  (the message is read from stdin when left out)")
	}
	text := strings.Join(rest[1:], " ")
	if len(rest) == 1 {
		data, err := io.ReadAll(stdin)
		if err != nil {
			return err
		}
		text = string(data)
	}
	options := sendOptions{typeMode: "auto", toWorker: toWorker}
	if always {
		options.typeMode = "always"
	} else if never {
		options.typeMode = "never"
	}
	result, err := sendMessage(cfg, rest[0], text, options)
	if err != nil {
		return err
	}
	fmt.Fprintln(stdout, result.Summary)
	return nil
}

// inboxCommand is `kizuna inbox`: print and file this instance's messages, or,
// with --hook, answer a Claude Code hook. A hook must never break the agent
// it runs in, so in that mode every failure is silent and exits 0.
func inboxCommand(cfg Config, args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) >= 1 && args[0] == "--hook" {
		writeHookResponse(selfInstanceDir(cfg), stdin, stdout)
		return nil
	}
	if rest, mod := takeFlag(args, "--mod"); mod {
		rest, drain := takeFlag(rest, "--drain")
		if len(rest) > 0 {
			return errors.New("usage: kizuna inbox --mod [--drain]  (the kizuna-inbox mod's poll)")
		}
		return answerModPoll(selfInstanceDir(cfg), drain, stdout)
	}
	rest, peek := takeFlag(args, "--peek")
	if len(rest) > 1 {
		return errors.New("usage: kizuna inbox [--peek] [id]  (the id defaults to the instance this runs in)")
	}
	lockDir := selfInstanceDir(cfg)
	if len(rest) == 1 {
		p, err := resolvePeer(collectPeers(cfg), rest[0])
		if err != nil {
			return err
		}
		lockDir = p.lockDir
	}
	if lockDir == "" {
		return errors.New("this is not running inside a kizuna-launched session; name the instance: kizuna inbox <id>")
	}
	var messages []message
	if peek {
		messages = inboxMessages(lockDir)
	} else {
		messages = drainInbox(lockDir)
	}
	if len(messages) == 0 {
		fmt.Fprintln(stdout, "no messages")
		return nil
	}
	fmt.Fprintln(stdout, renderMessages(messages))
	return nil
}

// writeHookResponse answers PostToolUse, Stop and UserPromptSubmit. Stop is
// answered by blocking with the messages as the reason, which is how a hook
// hands Claude Code something to do before it stops; the loop ends by itself
// because the inbox is empty the next time round.
func writeHookResponse(lockDir string, stdin io.Reader, stdout io.Writer) {
	var input struct {
		HookEventName string `json:"hook_event_name"`
		// AgentID is set when the hook fires inside one of the session's
		// subagents, which run in the same process and share its hooks.
		AgentID string `json:"agent_id"`
		hookToolCall
	}
	data, _ := io.ReadAll(io.LimitReader(stdin, 1<<20))
	_ = json.Unmarshal(data, &input)
	if lockDir != "" && input.HookEventName == "PostToolUse" {
		// Before the subagent check: an ask a subagent posted is the
		// session's to hear about, since the subagent will be gone.
		noteKumikoCall(lockDir, input.hookToolCall, time.Now())
	}
	if lockDir == "" || input.AgentID != "" {
		// The mail is the session's, not a subagent's: handed to a subagent
		// it would be acted on by an agent the sender never meant, and lost
		// with it when the subagent returns. The main thread's next tool
		// call or stop reads it instead.
		return
	}
	messages := drainInbox(lockDir)
	if len(messages) == 0 {
		return
	}
	text := renderMessages(messages)
	var response any
	switch input.HookEventName {
	case "Stop":
		response = map[string]string{"decision": "block", "reason": text}
	case "PostToolUse", "UserPromptSubmit", "SessionStart":
		response = map[string]any{"hookSpecificOutput": map[string]string{
			"hookEventName": input.HookEventName, "additionalContext": text,
		}}
	default:
		// An event this does not know how to answer: put the messages back
		// rather than lose them.
		for _, m := range messages {
			_ = os.Rename(filepath.Join(inboxPath(lockDir), readDirectory, filepath.Base(m.path)), m.path)
		}
		return
	}
	encoded, err := json.Marshal(response)
	if err != nil {
		return
	}
	fmt.Fprintln(stdout, string(encoded))
}

// --- ai integrate messaging -------------------------------------------------

// aiExecutable is the command hooks and the MCP server run. The PATH lookup
// comes first because it is the path that survives a reinstall; the running
// binary is the fallback for an ai that is not on PATH.
func aiExecutable() string {
	if path, err := exec.LookPath(appName); err == nil {
		if abs, err := filepath.Abs(path); err == nil {
			return abs
		}
	}
	if path, err := os.Executable(); err == nil {
		return path
	}
	return appName
}

func claudeSettingsPath(profile Profile) (string, error) {
	root, err := profileRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, profile.Name, "claude", "settings.json"), nil
}

// messagingDelivery reports what `kizuna integrate messaging` left in a profile:
// "hooks" when Claude Code drains the inbox by itself, "mcp" when the agent
// has the tools to read it, empty when neither.
func messagingDelivery(profile Profile) string {
	if profile.Provider == "claude" {
		if path, err := claudeSettingsPath(profile); err == nil {
			if data, err := os.ReadFile(path); err == nil && bytes.Contains(data, []byte(messagingHookArgs)) {
				return "hooks"
			}
		}
	}
	if servers, err := readMCPServers(profile); err == nil {
		for _, server := range servers {
			if (server.Name == messagingMCPName || server.Name == legacyMessagingMCPName) && len(server.Args) >= 2 && server.Args[0] == "mcp" && server.Args[1] == "serve" {
				return "mcp"
			}
		}
	}
	return ""
}

func integrateMessaging(profile Profile, off bool, stdout io.Writer) error {
	if !supportsMCP(profile) {
		return fmt.Errorf("provider %q keeps no MCP configuration this launcher can write, so it cannot be given the messaging tools", profile.Provider)
	}
	executable := aiExecutable()
	if off {
		if profile.Provider == "claude" {
			if err := setMessagingHooks(profile, "", false); err != nil {
				return err
			}
			if err := removeInboxMod(profile); err != nil {
				return err
			}
		}
		if err := removeMessagingServers(profile); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s no longer reads its inbox by itself, and has no kizuna messaging tools\n", profile.Name)
		return nil
	}
	// The server an older binary registered under its own name goes, or the
	// agent would be handed every tool twice.
	if err := removeMessagingServers(profile); err != nil {
		return err
	}
	server := mcpServer{Name: messagingMCPName, Transport: mcpStdio, Command: executable, Args: []string{"mcp", "serve"}}
	if err := mergeMCPServers(profile, []mcpServer{server}); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "%s has the kizuna MCP server (list_peers, send_message, read_inbox, search_sessions, and the watchdog tools)\n", profile.Name)
	if profile.Provider != "claude" {
		fmt.Fprintf(stdout, "%s has no hooks this launcher can use, so it reads its inbox only when it calls read_inbox; `kizuna send --type` nudges it\n", profile.Provider)
		return nil
	}
	if err := setMessagingHooks(profile, executable+" "+messagingHookArgs, true); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "%s reads messages by itself: at its next tool call, before it stops, and when you type (%s)\n", profile.Name, strings.Join(messagingHookEvents, ", "))
	if err := installInboxMod(profile); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "%s has the %s mod: an idle session takes a message as a prompt of its own, with nothing typed into its pane\n", profile.Name, inboxModName)
	fmt.Fprintln(stdout, "sessions already running pick the hooks and the mod up when they restart")
	return nil
}

// setMessagingHooks adds or removes this launcher's hook entries in a Claude
// profile's settings.json, leaving every other key and every other hook as it
// was. An entry is ours when its command ends in messagingHookArgs.
func setMessagingHooks(profile Profile, command string, on bool) error {
	path, err := claudeSettingsPath(profile)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	settings := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &settings); err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
	}
	hooks := map[string][]json.RawMessage{}
	if raw, ok := settings["hooks"]; ok {
		if err := json.Unmarshal(raw, &hooks); err != nil {
			return fmt.Errorf("read %s: hooks: %w", path, err)
		}
	}
	for _, event := range messagingHookEvents {
		kept := make([]json.RawMessage, 0, len(hooks[event]))
		for _, group := range hooks[event] {
			if !bytes.Contains(group, []byte(messagingHookArgs)) {
				kept = append(kept, group)
			}
		}
		if on {
			group := map[string]any{"hooks": []map[string]any{{"type": "command", "command": command, "timeout": 10}}}
			if event == "PostToolUse" {
				group["matcher"] = "*"
			}
			encoded, err := json.Marshal(group)
			if err != nil {
				return err
			}
			kept = append(kept, encoded)
		}
		if len(kept) == 0 {
			delete(hooks, event)
		} else {
			hooks[event] = kept
		}
	}
	if len(hooks) == 0 {
		delete(settings, "hooks")
	} else {
		encoded, err := json.Marshal(hooks)
		if err != nil {
			return err
		}
		settings["hooks"] = encoded
	}
	merged, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(merged, '\n'))
}

// removeMessagingServers drops the messaging server under its current name
// and under the name an older binary used, the latter only when it really is
// ours: a server called "ai" that does not run `mcp serve` is someone else's.
func removeMessagingServers(profile Profile) error {
	servers, err := readMCPServers(profile)
	if err != nil {
		return removeMCPServer(profile, messagingMCPName)
	}
	for _, server := range servers {
		ours := len(server.Args) >= 2 && server.Args[0] == "mcp" && server.Args[1] == "serve"
		if server.Name == messagingMCPName || (server.Name == legacyMessagingMCPName && ours) {
			if err := removeMCPServer(profile, server.Name); err != nil {
				return err
			}
		}
	}
	return nil
}
