package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// What the agents on this computer are doing, for Kumiko's Agent page. The
// user asks for it with `kizuna kumiko --share`: nothing here runs otherwise.
//
// It sends one whole picture of the computer each time, so a repeat changes
// nothing and a session missing from it is one whose terminal closed. The
// picture says what a session is doing in the words the agent gave the step,
// and never the command, the file or the output: those can hold anything.
// doc/kumiko.md, "What your agents are doing", is the account.

const (
	// kumikoComputerFile holds the id Kumiko knows this computer by.
	kumikoComputerFile = "kumiko-computer.json"
	// kumikoAlive is how often the picture is sent when nothing changed. It is
	// how Kumiko tells a quiet agent from a computer that is off.
	kumikoAlive    = time.Minute
	liveTextRunes  = 160
	liveTitleRunes = 200
)

var (
	kumikoComputerID = regexp.MustCompile(`^[0-9a-f]{32}$`)
	// kumikoComputerName is also written into a systemd unit, inside quotes.
	kumikoComputerName = regexp.MustCompile(`^[^"'\\$[:cntrl:]]{1,60}$`)
)

// computerName is what the user calls this computer, or its host name.
func computerName(name string) (string, error) {
	if name == "" {
		return os.Hostname()
	}
	if !kumikoComputerName.MatchString(name) {
		return "", fmt.Errorf("%q cannot name this computer: use up to 60 characters, and no quotes, backslashes or dollar signs", name)
	}
	return name, nil
}

// liveStep is one tool call as somebody else may read it: its kind, and the
// description the agent wrote for it when there is one.
type liveStep struct {
	Kind string `json:"kind"`
	Text string `json:"text,omitempty"`
}

// liveQueue is the kizuna queue a session stands in. Place is its turn, 0 once
// it has its slot.
type liveQueue struct {
	Name  string `json:"name"`
	Place int    `json:"place"`
}

type sharedSession struct {
	// Key is the conversation, which survives a resume, or the instance for a
	// provider that names none.
	Key      string `json:"key"`
	Title    string `json:"title"`
	Goal     string `json:"goal,omitempty"`
	Provider string `json:"provider"`
	Account  string `json:"account"`
	Repo     string `json:"repo,omitempty"`
	Branch   string `json:"branch,omitempty"`
	Started  int64  `json:"startedAt,omitempty"`
	// Activity is "working", "idle", "prompt" (stuck at a prompt in its
	// terminal, which Prompt names) or "unknown", for an agent that can only
	// be seen to run.
	Activity string `json:"activity"`
	Prompt   string `json:"prompt,omitempty"`
	// Stopped is when an idle session last wrote anything. A working one goes
	// without, or the picture would differ at every look.
	Stopped int64       `json:"stoppedAt,omitempty"`
	Queue   []liveQueue `json:"queues,omitempty"`
	Step    *liveStep   `json:"step,omitempty"`
	// Said is how its last text ends.
	Said string `json:"said,omitempty"`
	// Headless is a run nobody types into, and Lead the key of the session
	// that started it.
	Headless bool   `json:"headless,omitempty"`
	Lead     string `json:"lead,omitempty"`
	// Asks are the requests it posted that nobody has answered yet, so Kumiko
	// does not have to guess from a name whose they are.
	Asks []string `json:"asks,omitempty"`
}

type sharedComputer struct {
	Name     string          `json:"name"`
	Sessions []sharedSession `json:"sessions"`
	// Talks says that what is said in them is sent too, and Delivers that what
	// the user writes there reaches them (kumikowrite.go). Kumiko offers
	// neither for a computer that does not say so.
	Talks    bool `json:"talks,omitempty"`
	Delivers bool `json:"delivers,omitempty"`
}

// newestStep reads the newest tool call in one assistant entry as a step. Only
// a shell command and an agent launch carry a description written for a reader;
// the same field on another tool is that tool's own input, so it stays here.
func newestStep(content json.RawMessage) liveStep {
	var items []struct {
		Type  string          `json:"type"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	}
	if json.Unmarshal(content, &items) != nil {
		return liveStep{}
	}
	for index := len(items) - 1; index >= 0; index-- {
		if items[index].Type != "tool_use" {
			continue
		}
		step := liveStep{Kind: stepKind(items[index].Name)}
		if step.Kind == "command" || step.Kind == "agents" {
			var input struct {
				Description string `json:"description"`
			}
			_ = json.Unmarshal(items[index].Input, &input)
			step.Text = liveLine(input.Description, liveTextRunes)
		}
		return step
	}
	return liveStep{}
}

// stepKind names what a tool does. The reader's app puts it into words, in the
// reader's language.
func stepKind(tool string) string {
	switch tool {
	case "Bash", "BashOutput", "Monitor":
		return "command"
	case "Edit", "MultiEdit", "Write", "NotebookEdit":
		return "edit"
	case "Read", "Grep", "Glob", "LS", "LSP", "ToolSearch":
		return "read"
	case "WebFetch", "WebSearch":
		return "web"
	case "Agent", "Task", "Workflow":
		return "agents"
	case "SendMessage", "mcp__kizuna__send_message":
		return "message"
	}
	return "tool"
}

// newestLastLine is the last line of the newest text in one assistant entry,
// without its Markdown marks. A report ends on what happens next, which is the
// one line of it worth reading in a list.
func newestLastLine(content json.RawMessage) string {
	var items []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &items) != nil {
		return ""
	}
	for index := len(items) - 1; index >= 0; index-- {
		if items[index].Type != "text" {
			continue
		}
		lines := strings.Split(items[index].Text, "\n")
		for line := len(lines) - 1; line >= 0; line-- {
			if text := plainLine(lines[line]); text != "" {
				return lineEnd(text, liveTextRunes)
			}
		}
	}
	return ""
}

var sentenceStart = regexp.MustCompile(`[.!?][)"'”’]*\s+`)

// lineEnd is as many of a line's last sentences as fit, since its end is what is
// asked for. When not even one does, it is the last words after an ellipsis.
func lineEnd(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	for _, at := range sentenceStart.FindAllStringIndex(text, -1) {
		if rest := text[at[1]:]; rest != "" && utf8.RuneCountInString(rest) <= limit {
			return rest
		}
	}
	runes := []rune(text)
	rest := string(runes[len(runes)-limit+1:])
	if _, words, cut := strings.Cut(rest, " "); cut && words != "" {
		rest = words
	}
	return "…" + rest
}

var (
	lineLead     = regexp.MustCompile(`^(?:[-*+>]\s+|#{1,6}\s+|\d+[.)]\s+|\|\s*)+`)
	lineLink     = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	lineEmphasis = strings.NewReplacer("**", "", "__", "", "`", "")
)

// plainLine is empty for a line that is only marks: a rule, a fence, the
// border of a table.
func plainLine(line string) string {
	line = lineLead.ReplaceAllString(strings.TrimSpace(line), "")
	line = lineEmphasis.Replace(lineLink.ReplaceAllString(line, "$1"))
	if strings.Trim(line, "-=*_|:~ \t") == "" {
		return ""
	}
	return strings.Join(strings.Fields(line), " ")
}

func liveLine(text string, limit int) string {
	return capRunes(strings.Join(strings.Fields(text), " "), limit)
}

// liveQueues reads back what annotatePeerQueues wrote on a peer.
func liveQueues(label string) []liveQueue {
	var queues []liveQueue
	for _, part := range strings.Split(label, "; ") {
		if name, ok := strings.CutPrefix(part, "running "); ok {
			queues = append(queues, liveQueue{Name: name})
			continue
		}
		if rest, ok := strings.CutPrefix(part, "waiting "); ok {
			cut := strings.LastIndex(rest, " (")
			place := 0
			if cut < 0 {
				continue
			}
			if _, err := fmt.Sscanf(rest[cut+2:], "%d", &place); err == nil && place > 0 {
				queues = append(queues, liveQueue{Name: rest[:cut], Place: place})
			}
		}
	}
	return queues
}

func describeLive(p peer, asks []string) sharedSession {
	// The picture is compared with the last one, so it needs one order.
	sort.Strings(asks)
	session := sharedSession{
		Key:      liveKey(p),
		Title:    liveLine(p.Title, liveTitleRunes),
		Goal:     p.Goal,
		Provider: p.Provider,
		Account:  p.Profile,
		Repo:     p.Repo,
		Branch:   p.Branch,
		Queue:    liveQueues(p.Queue),
		Said:     p.activity.lastLine,
		Headless: p.Headless,
		Asks:     asks,
	}
	if !p.Started.IsZero() {
		session.Started = p.Started.UnixMilli()
	}
	if p.activity.step.Kind != "" {
		step := p.activity.step
		session.Step = &step
	}
	switch p.State {
	case "busy":
		session.Activity = "working"
	case "idle":
		session.Activity = "idle"
		if !p.activity.lastAt.IsZero() {
			session.Stopped = p.activity.lastAt.UnixMilli()
		}
	case "waiting":
		session.Activity, session.Prompt = "prompt", liveLine(p.Prompt, 80)
	default:
		session.Activity = "unknown"
	}
	return session
}

// liveSharer remembers between two looks what the next one needs.
type liveSharer struct {
	// route is which agents are this service's, and where its state is.
	route    kumikoRoute
	client   kumikoClient
	probe    kumikoProbe
	computer string
	name     string
	// last is each instance as it was last described.
	last map[string]sharedSession
	sent []byte
	at   time.Time
	// conversations sends what was said too, and talked is how far into each
	// session's transcript Kumiko says it has it.
	conversations bool
	talked        map[string]int64
}

// look describes every agent running here.
func (s *liveSharer) look(peers []peer, asks map[string]kumikoAsk) sharedComputer {
	computer := sharedComputer{Name: s.name, Sessions: []sharedSession{}, Talks: s.conversations, Delivers: true}
	seen := map[string]sharedSession{}
	own := map[string][]string{}
	for id, ask := range asks {
		if p, running := findAsker(peers, ask); running && ask.Answered.IsZero() {
			own[p.ID] = append(own[p.ID], id)
		}
	}
	for _, p := range peers {
		// Claude Code did not answer this time. Without the conversation's id
		// the session would look closed, and a stranger opened in its place.
		if p.Provider == "claude" && p.Session == "" {
			if before, known := s.last[p.ID]; known {
				seen[p.ID] = before
			}
			continue
		}
		seen[p.ID] = describeLive(p, own[p.ID])
	}
	for _, p := range peers {
		session, ok := seen[p.ID]
		if !ok {
			continue
		}
		if lead, ok := seen[p.Lead]; ok && p.Lead != p.ID {
			session.Lead = lead.Key
		}
		computer.Sessions = append(computer.Sessions, session)
	}
	s.last = seen
	return computer
}

// round sends the picture when it changed, and once a minute when it did not,
// then what was said since the last one, and tells the sessions what waits for
// them there.
func (s *liveSharer) round(ctx context.Context, cfg Config, stdout io.Writer) error {
	state, err := readRouteState(s.route)
	if err != nil {
		return err
	}
	// The others are another service's, or nobody's: none of what follows
	// says a word about them.
	peers := s.route.scope(s.probe.peers(cfg))
	if err := s.sendPicture(ctx, s.look(peers, state.Asks)); err != nil {
		return err
	}
	if err := s.tellWritten(ctx, peers, stdout); err != nil || !s.conversations {
		return err
	}
	return s.sendTalk(ctx, peers)
}

func (s *liveSharer) sendPicture(ctx context.Context, computer sharedComputer) error {
	picture, err := json.Marshal(computer)
	if err != nil {
		return err
	}
	now := s.probe.now()
	if string(picture) == string(s.sent) && now.Sub(s.at) < kumikoAlive {
		return nil
	}
	// A Kumiko older than conversations does not answer how far it has each, and
	// is sent none.
	var reply struct {
		Conversations map[string]int64 `json:"conversations"`
	}
	err = s.client.call(ctx, http.MethodPut, "/api/agent/computers/"+url.PathEscape(s.computer), picture, &reply)
	var refused kumikoStatusError
	if errors.As(err, &refused) && refused.status == http.StatusNotFound {
		return fmt.Errorf("%s does not take what agents are doing: its version is older than --share", s.client.base)
	}
	if err != nil {
		return err
	}
	s.sent, s.at, s.talked = picture, now, reply.Conversations
	return nil
}

// kumikoComputer is the id this computer goes by, made the first time. A
// random one, because a host name changes and two computers can share it. Each
// route has its own, because a Kumiko keeps one picture per id, and two
// services sending to the same one would otherwise replace each other's.
func kumikoComputer(route kumikoRoute) (string, error) {
	var id string
	err := withKumikoLock(kumikoLockFile, true, func(dir string) error {
		path := filepath.Join(dir, route.computerFile())
		var held struct {
			ID string `json:"id"`
		}
		data, err := os.ReadFile(path)
		if err == nil && json.Unmarshal(data, &held) == nil && kumikoComputerID.MatchString(held.ID) {
			id = held.ID
			return nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		random := make([]byte, 16)
		if _, err := rand.Read(random); err != nil {
			return err
		}
		id = hex.EncodeToString(random)
		return writeFileAtomic(path, []byte(fmt.Sprintf("{\n  \"id\": %q\n}\n", id)))
	})
	return id, err
}

func newLiveSharer(route kumikoRoute, client kumikoClient, probe kumikoProbe, share kumikoShare) (*liveSharer, error) {
	computer, err := kumikoComputer(route)
	if err != nil {
		return nil, err
	}
	name, err := computerName(share.name)
	if err != nil {
		return nil, err
	}
	return &liveSharer{route: route, client: client, probe: probe, computer: computer, name: name, conversations: share.conversations}, nil
}

// printLive writes the picture instead of sending it, so somebody can read
// exactly what leaves the machine before turning it on.
func printLive(cfg Config, route kumikoRoute, probe kumikoProbe, share kumikoShare, stdout io.Writer) error {
	state, err := readRouteState(route)
	if err != nil {
		return err
	}
	name, err := computerName(share.name)
	if err != nil {
		return err
	}
	peers := route.scope(probe.peers(cfg))
	printed := struct {
		sharedComputer
		Conversations []talkBatch `json:"conversations,omitempty"`
	}{sharedComputer: (&liveSharer{name: name, conversations: share.conversations}).look(peers, state.Asks)}
	if share.conversations {
		printed.Conversations = allTalk(peers)
	}
	data, err := json.Marshal(printed)
	if err != nil {
		return err
	}
	// What is printed is what would be sent, so it passes the same rewrite.
	if data, err = outgoingJSON(data); err != nil {
		return err
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, data, "", "  "); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, indented.String())
	return err
}
