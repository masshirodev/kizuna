package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"
)

// An agent asks its user something through Kumiko (an "ask" in its Agent
// module) and stops. The user answers on a phone, and nothing tells the
// session that asked. `kizuna kumiko --watch` is what does: it polls Kumiko
// for answers nobody has collected, and leaves a notice in the inbox of the
// session each ask came from, which wakes it the way `kizuna send` does.
//
// Which session asked is never guessed from the ask. The messaging hook runs
// after every tool call a Claude session makes, so it sees the ask being
// posted and records whose it is. doc/kumiko.md is the account.

const (
	kumikoStateFile     = "kumiko.json"
	kumikoLockFile      = ".kumiko.lock"
	kumikoRoundLockFile = ".kumiko-round.lock"
	kumikoUnit          = "kizuna-kumiko"
	kumikoDefaultURL    = "https://kumiko.ink"
	kumikoDefaultToken  = "KUMIKO_TOKEN"
	// kumikoInterval is one small indexed read, and nothing else happens in a
	// round that finds no answer.
	kumikoInterval = 15 * time.Second
	// kumikoMaxWait caps the back-off while Kumiko cannot be reached.
	kumikoMaxWait = 5 * time.Minute
	// kumikoRetry spaces the attempts at an answer whose session is not
	// running: each asks every profile's CLI what it has open.
	kumikoRetry = 5 * time.Minute
	// kumikoLook spaces the reads of an ask nobody has answered, which is how
	// one the user cancelled is noticed: the answers read leaves those out.
	kumikoLook = 5 * time.Minute
	// kumikoAnswerKeep is how long an answer waits for its session to be
	// resumed, and kumikoAskKeep how long an unanswered ask is remembered.
	kumikoAnswerKeep = 14 * 24 * time.Hour
	kumikoAskKeep    = 90 * 24 * time.Hour
	// kumikoPage is how many answers Kumiko returns at once.
	kumikoPage         = 100
	kumikoResponseMax  = 4 << 20
	kumikoCallDeadline = 20 * time.Second
	// kumikoSender names the notice where a message names its sender.
	kumikoSender = "Kumiko"
)

var (
	kumikoAskID     = regexp.MustCompile(`^ar_[0-9a-zA-Z]+$`)
	kumikoTokenName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// kumikoAsk is one ask a session here posted, until its answer is handed over.
type kumikoAsk struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// Session is the conversation that asked, which survives a resume.
	// LockDir is the instance it ran in, for a conversation that was cleared
	// since. Peer is set instead of both for an ask whose Kumiko session is
	// named after a kizuna id, the way an agent without hooks says who it is.
	Session string `json:"session,omitempty"`
	LockDir string `json:"lock_dir,omitempty"`
	Peer    string `json:"peer,omitempty"`
	// Kumiko is the address of the Kumiko it was posted to, as kumikoBase writes
	// it, so that only the service talking to that one looks it up (route.go).
	// Server is the MCP server it went through. An ask with no Kumiko was
	// written by an older kizuna, or through a server whose address is not in
	// the profile's files, and is the unnamed service's.
	Kumiko string    `json:"kumiko,omitempty"`
	Server string    `json:"server,omitempty"`
	Posted time.Time `json:"posted"`
	// Answered is when the user answered or cancelled it, zero until a round
	// has seen that. Cancelled says which.
	Answered  time.Time `json:"answered,omitzero"`
	Cancelled bool      `json:"cancelled,omitempty"`
	// Looked is when an ask still open was last read on its own.
	Looked time.Time `json:"looked,omitzero"`
	// Tried is the last attempt that found no session to tell.
	Tried time.Time `json:"tried,omitzero"`
}

func (ask kumikoAsk) outcome() string {
	if ask.Cancelled {
		return "cancelled"
	}
	return "answered"
}

type kumikoState struct {
	// Cursor is Kumiko's own bookmark: the answers before it were seen.
	Cursor string               `json:"cursor,omitempty"`
	Asks   map[string]kumikoAsk `json:"asks"`
	// Told is each message the user wrote that its session was told about.
	Told map[string]kumikoTold `json:"told,omitempty"`
}

func kumikoDir() (string, error) {
	base, err := configBase()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, appName), nil
}

func readKumikoState() (kumikoState, error) {
	state := kumikoState{Asks: map[string]kumikoAsk{}}
	dir, err := kumikoDir()
	if err != nil {
		return state, err
	}
	data, err := os.ReadFile(filepath.Join(dir, kumikoStateFile))
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return state, fmt.Errorf("read %s: %w", kumikoStateFile, err)
	}
	if state.Asks == nil {
		state.Asks = map[string]kumikoAsk{}
	}
	return state, nil
}

// errKumikoBusy is a lock somebody else holds, for a caller that does not wait.
var errKumikoBusy = errors.New("another round is running")

// withKumikoLock runs fn while holding one of the two lock files.
func withKumikoLock(name string, wait bool, fn func(dir string) error) error {
	dir, err := kumikoDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(lock.Fd()), how); err != nil {
		if !wait && errors.Is(err, syscall.EWOULDBLOCK) {
			return errKumikoBusy
		}
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	return fn(dir)
}

// updateKumikoState is the one way the state file changes, so a hook recording
// an ask and a round marking another answered cannot lose each other's write.
// Nothing slow runs under the lock: a hook waits on it inside a tool call.
func updateKumikoState(change func(*kumikoState)) error {
	return withKumikoLock(kumikoLockFile, true, func(dir string) error {
		state, err := readKumikoState()
		if err != nil {
			return err
		}
		change(&state)
		data, err := json.MarshalIndent(state, "", "  ")
		if err != nil {
			return err
		}
		return writeFileAtomic(filepath.Join(dir, kumikoStateFile), append(data, '\n'))
	})
}

// --- who asked -----------------------------------------------------------------

// hookToolCall is what a PostToolUse hook says about the call it follows.
type hookToolCall struct {
	SessionID    string          `json:"session_id"`
	Cwd          string          `json:"cwd"`
	ToolName     string          `json:"tool_name"`
	ToolInput    json.RawMessage `json:"tool_input"`
	ToolResponse json.RawMessage `json:"tool_response"`
}

// kumikoTool is the operation an MCP tool name ends in, whatever the server
// was registered as ("mcp__lattice__postAgentRequests").
func kumikoTool(name string) string {
	if !strings.HasPrefix(name, "mcp__") {
		return ""
	}
	return name[strings.LastIndex(name, "__")+2:]
}

// noteKumikoCall records the ask a session just posted, and forgets one it
// just collected or closed itself. It runs inside the hook of every tool call,
// so it looks no further than the name unless the call is one of the three,
// and it is silent: a hook must never break the agent it runs in.
func noteKumikoCall(lockDir string, call hookToolCall, now time.Time) {
	switch kumikoTool(call.ToolName) {
	case "postAgentRequests":
		var reply struct {
			Data struct {
				Request struct {
					ID    string `json:"id"`
					Title string `json:"title"`
				} `json:"request"`
			} `json:"data"`
		}
		if json.Unmarshal([]byte(mcpResponseText(call.ToolResponse)), &reply) != nil {
			return
		}
		ask := reply.Data.Request
		if !kumikoAskID.MatchString(ask.ID) {
			return
		}
		server := kumikoToolServer(call.ToolName)
		kumiko := mcpServerKumiko(server, call.Cwd)
		_ = updateKumikoState(func(state *kumikoState) {
			// A service forgets its own old asks. One posted to a Kumiko no
			// service here talks to has only this to forget it.
			for id, old := range state.Asks {
				if kumikoExpired(old, now) {
					delete(state.Asks, id)
				}
			}
			state.Asks[ask.ID] = kumikoAsk{ID: ask.ID, Title: ask.Title, Session: call.SessionID, LockDir: lockDir, Kumiko: kumiko, Server: server, Posted: now}
		})
	case "postAgentRequestsByIdAck", "postAgentRequestsByIdWithdraw":
		var input struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(call.ToolInput, &input) != nil {
			return
		}
		if state, err := readKumikoState(); err != nil || state.Asks[input.ID].ID == "" {
			return
		}
		_ = updateKumikoState(func(state *kumikoState) { delete(state.Asks, input.ID) })
	}
}

// mcpResponseText is the text of an MCP tool's result, which reaches a hook as
// the list of content blocks, as an object holding that list, or as a string.
func mcpResponseText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var blocks []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var b strings.Builder
		for _, block := range blocks {
			b.WriteString(block.Text)
		}
		return b.String()
	}
	var result struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &result) == nil && len(result.Content) > 0 {
		return mcpResponseText(result.Content)
	}
	return ""
}

// findAsker is the live agent an ask belongs to: the one with the conversation
// that asked, wherever it runs now, then the instance that asked, whose
// conversation may have been cleared since. An instance that started after the
// ask was posted is another one that reuses the directory.
func findAsker(peers []peer, ask kumikoAsk) (peer, bool) {
	for _, p := range peers {
		if ask.Session != "" && p.Session == ask.Session {
			return p, true
		}
	}
	for _, p := range peers {
		if ask.LockDir != "" && p.lockDir == ask.LockDir && !p.Started.After(ask.Posted) {
			return p, true
		}
	}
	for _, p := range peers {
		if ask.Peer != "" && p.ID == ask.Peer {
			return p, true
		}
	}
	return peer{}, false
}

// namesInstance reports whether a Kumiko session's name is a kizuna id, which
// is how an agent whose CLI has no hooks says where its answer goes. Any other
// name is left alone: a wrong guess would interrupt somebody else's work.
func namesInstance(cfg Config, name string) bool {
	profileName, run, nested := strings.Cut(name, "/")
	if nested && !strings.HasPrefix(run, "run-") {
		return false
	}
	for _, profile := range cfg.Profiles {
		if profile.Name == profileName {
			return true
		}
	}
	return false
}

// --- Kumiko's API --------------------------------------------------------------

type kumikoClient struct {
	base  string
	token string
	http  *http.Client
}

// kumikoBase checks an address before a token is ever sent to it: https, or
// plain http to this machine alone.
func kumikoBase(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || strings.ContainsAny(u.Host, "\"'\\$%` ") {
		return "", fmt.Errorf("%q is not an address like %s", raw, kumikoDefaultURL)
	}
	local := u.Hostname() == "localhost"
	if ip := net.ParseIP(u.Hostname()); ip != nil && ip.IsLoopback() {
		local = true
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return "", fmt.Errorf("%q would send the token unencrypted: use https", raw)
	}
	return u.Scheme + "://" + u.Host, nil
}

func newKumikoClient(address, tokenEnv string) (kumikoClient, error) {
	base, err := kumikoBase(address)
	if err != nil {
		return kumikoClient{}, err
	}
	token := strings.TrimSpace(os.Getenv(tokenEnv))
	if token == "" {
		return kumikoClient{}, fmt.Errorf("%s is not set: put a Kumiko API token that can read asks (the agent scope) in it", tokenEnv)
	}
	return kumikoClient{base: base, token: token, http: &http.Client{
		Timeout: kumikoCallDeadline,
		// A redirect is a sign-in page or another host, and neither is
		// somewhere to take the token.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (c kumikoClient) get(ctx context.Context, path string, query url.Values, out any) error {
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	return c.call(ctx, http.MethodGet, path, nil, out)
}

func (c kumikoClient) call(ctx context.Context, method, path string, body []byte, out any) error {
	if len(body) > 0 {
		// Every body that leaves goes through here, so nothing can skip this.
		var err error
		if body, err = outgoingJSON(body); err != nil {
			return err
		}
	}
	request, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	request.Header.Set("Accept", "application/json")
	if len(body) > 0 {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("%s could not be reached: %w", c.base, errors.Unwrap(err))
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, kumikoResponseMax))
	if err != nil {
		return fmt.Errorf("%s stopped answering: %w", c.base, err)
	}
	if response.StatusCode != http.StatusOK {
		return kumikoRefusal(c.base, response.StatusCode, data)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s did not answer as Kumiko's API does", c.base)
	}
	return nil
}

// kumikoStatusError is a refusal, kept apart from an unreachable server so that
// a caller can tell "that ask is gone" from "try again".
type kumikoStatusError struct {
	status int
	text   string
}

func (e kumikoStatusError) Error() string { return e.text }

func kumikoRefusal(base string, status int, body []byte) error {
	var reply struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &reply)
	text := fmt.Sprintf("%s answered %d", base, status)
	if reply.Error.Code != "" {
		text += " " + reply.Error.Code
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		text += ": check the token, its agent scope, and that it belongs to this address"
	}
	return kumikoStatusError{status: status, text: text}
}

type kumikoAnswer struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	AnsweredAt int64  `json:"answeredAt"`
	Session    *struct {
		Name string `json:"name"`
	} `json:"session"`
}

// answeredSince reads every uncollected answer after cursor, and the cursor to
// use next time.
func (c kumikoClient) answeredSince(ctx context.Context, cursor string) ([]kumikoAnswer, string, error) {
	var all []kumikoAnswer
	for {
		var page struct {
			Requests []kumikoAnswer `json:"requests"`
			Cursor   *string        `json:"cursor"`
		}
		query := url.Values{"status": {"answered"}, "acknowledged": {"false"}, "since": {cursor}}
		if err := c.get(ctx, "/api/agent/requests", query, &page); err != nil {
			return nil, "", err
		}
		if page.Cursor == nil {
			return nil, "", fmt.Errorf("%s did not answer as Kumiko's API does", c.base)
		}
		all = append(all, page.Requests...)
		if len(page.Requests) < kumikoPage || *page.Cursor == cursor {
			return all, *page.Cursor, nil
		}
		cursor = *page.Cursor
	}
}

// kumikoStanding is how an ask stands in Kumiko. An ask that no longer exists
// has the status "gone".
type kumikoStanding struct {
	Status         string `json:"status"`
	AcknowledgedAt *int64 `json:"acknowledgedAt"`
}

func (c kumikoClient) standing(ctx context.Context, id string) (kumikoStanding, error) {
	var reply struct {
		Request kumikoStanding `json:"request"`
	}
	err := c.get(ctx, "/api/agent/requests/"+url.PathEscape(id), nil, &reply)
	var refused kumikoStatusError
	if errors.As(err, &refused) && refused.status == http.StatusNotFound {
		return kumikoStanding{Status: "gone"}, nil
	}
	return reply.Request, err
}

// --- a round -------------------------------------------------------------------

type kumikoProbe struct {
	peers func(Config) []peer
	now   func() time.Time
}

func liveKumikoProbe() kumikoProbe {
	return kumikoProbe{peers: collectPeers, now: time.Now}
}

// kumikoRound asks Kumiko once and hands over what was answered. The cursor and
// the answers it brought are saved together before anything is delivered, so a
// round that dies half way tells a session twice at worst, never not at all.
func kumikoRound(ctx context.Context, cfg Config, route kumikoRoute, client kumikoClient, probe kumikoProbe, stdout io.Writer) error {
	return withKumikoLock(route.roundLock(), false, func(string) error {
		state, err := readRouteState(route)
		if err != nil {
			return err
		}
		answers, cursor, err := client.answeredSince(ctx, state.Cursor)
		if err != nil {
			return err
		}
		now := probe.now()
		if len(answers) > 0 || cursor != state.Cursor || kumikoStale(state, now) {
			if err := updateRouteState(route, func(current *kumikoState) {
				current.Cursor = cursor
				markKumikoAnswers(cfg, route, current, answers)
				for id, ask := range current.Asks {
					if kumikoExpired(ask, now) {
						delete(current.Asks, id)
					}
				}
				state = *current
			}); err != nil {
				return err
			}
		}
		if state, err = lookAtOpenAsks(ctx, route, client, state, now); err != nil {
			return err
		}
		return deliverKumikoAnswers(ctx, cfg, route, client, probe, state, stdout)
	})
}

// lookAtOpenAsks reads the asks nobody has answered one by one, each every few
// minutes. One the user cancelled becomes news for its session, which would
// otherwise wait for an answer that is not coming. One that ended any other way
// is forgotten.
func lookAtOpenAsks(ctx context.Context, route kumikoRoute, client kumikoClient, state kumikoState, now time.Time) (kumikoState, error) {
	seen := map[string]kumikoStanding{}
	for id, ask := range state.Asks {
		since := ask.Looked
		if since.IsZero() {
			since = ask.Posted
		}
		if !ask.Answered.IsZero() || now.Sub(since) < kumikoLook {
			continue
		}
		standing, err := client.standing(ctx, id)
		if err != nil {
			return state, err
		}
		seen[id] = standing
	}
	if len(seen) == 0 {
		return state, nil
	}
	err := updateRouteState(route, func(current *kumikoState) {
		for id, standing := range seen {
			ask, ok := current.Asks[id]
			if !ok {
				continue
			}
			switch {
			case standing.Status == "cancelled":
				ask.Answered, ask.Cancelled = now, true
			// The user can still answer an expired ask, and an answered one is
			// the answers read's to notice.
			case standing.Status == "open", standing.Status == "expired", standing.Status == "answered" && standing.AcknowledgedAt == nil:
				ask.Looked = now
			default:
				delete(current.Asks, id)
				continue
			}
			current.Asks[id] = ask
		}
		state = *current
	})
	return state, err
}

func markKumikoAnswers(cfg Config, route kumikoRoute, state *kumikoState, answers []kumikoAnswer) {
	for _, answer := range answers {
		ask, known := state.Asks[answer.ID]
		if !known {
			if !kumikoAskID.MatchString(answer.ID) || answer.Session == nil || !namesInstance(cfg, answer.Session.Name) {
				continue
			}
			ask = kumikoAsk{ID: answer.ID, Title: answer.Title, Peer: answer.Session.Name, Kumiko: route.base, Posted: time.UnixMilli(answer.AnsweredAt)}
		}
		ask.Answered = time.UnixMilli(answer.AnsweredAt)
		state.Asks[answer.ID] = ask
	}
}

func kumikoExpired(ask kumikoAsk, now time.Time) bool {
	if !ask.Answered.IsZero() {
		return now.Sub(ask.Answered) > kumikoAnswerKeep
	}
	return now.Sub(ask.Posted) > kumikoAskKeep
}

func kumikoStale(state kumikoState, now time.Time) bool {
	for _, ask := range state.Asks {
		if kumikoExpired(ask, now) {
			return true
		}
	}
	return false
}

func deliverKumikoAnswers(ctx context.Context, cfg Config, route kumikoRoute, client kumikoClient, probe kumikoProbe, state kumikoState, stdout io.Writer) error {
	now := probe.now()
	var due []kumikoAsk
	for _, ask := range state.Asks {
		if !ask.Answered.IsZero() && (ask.Tried.IsZero() || now.Sub(ask.Tried) >= kumikoRetry) {
			due = append(due, ask)
		}
	}
	if len(due) == 0 {
		return nil
	}
	sort.Slice(due, func(i, j int) bool { return due[i].Answered.Before(due[j].Answered) })
	peers := probe.peers(cfg)
	var done, missed []string
	for _, ask := range due {
		p, running := findAsker(peers, ask)
		if running && !route.covers(p) {
			// Its agent works where another service's folders are. Looked at
			// again in a few minutes, in case it moves.
			missed = append(missed, ask.ID)
			continue
		}
		if !running {
			if ask.Tried.IsZero() {
				fmt.Fprintf(stdout, "%s (%q) was %s, but the session that asked is not running; it is told if it comes back within %d days\n",
					ask.ID, ask.Title, ask.outcome(), int(kumikoAnswerKeep.Hours()/24))
			}
			missed = append(missed, ask.ID)
			continue
		}
		if !ask.Tried.IsZero() {
			// It waited, so the session may have read it on its own since.
			standing, err := client.standing(ctx, ask.ID)
			if err != nil {
				missed = append(missed, ask.ID)
				continue
			}
			if standing.AcknowledgedAt != nil || standing.Status == "gone" {
				done = append(done, ask.ID)
				continue
			}
		}
		result, err := leaveMessage(p, message{From: kumikoSender, Kind: messageAnswer, Sent: now, Text: kumikoNotice(ask)}, "auto")
		if err != nil {
			fmt.Fprintf(stdout, "%s (%q): %v\n", ask.ID, ask.Title, err)
			missed = append(missed, ask.ID)
			continue
		}
		fmt.Fprintf(stdout, "%s (%q): %s\n", ask.ID, ask.Title, result.Summary)
		done = append(done, ask.ID)
	}
	return updateRouteState(route, func(current *kumikoState) {
		for _, id := range done {
			delete(current.Asks, id)
		}
		for _, id := range missed {
			if ask, ok := current.Asks[id]; ok {
				ask.Tried = now
				current.Asks[id] = ask
			}
		}
	})
}

// kumikoNotice says where the answer is, and never what it is: the agent reads
// it from Kumiko, so nothing on this machine can put words in the user's mouth.
func kumikoNotice(ask kumikoAsk) string {
	if ask.Cancelled {
		return fmt.Sprintf("Cancelled: %s (%q).\nThe user closed it without answering, which is not a No. Stop waiting for it. getAgentRequestsById, id %s, has their reason if they gave one.", ask.ID, ask.Title, ask.ID)
	}
	return fmt.Sprintf("Answered: %s (%q).\nRead it with getAgentRequestsById, id %s, then acknowledge it with postAgentRequestsByIdAck.", ask.ID, ask.Title, ask.ID)
}

// --- the service ---------------------------------------------------------------

// executableStamp changes when the binary at path is replaced.
func executableStamp(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d %d", info.ModTime().UnixNano(), info.Size())
}

func kumikoWait(failures int) time.Duration {
	wait := kumikoInterval
	for ; failures > 0 && wait < kumikoMaxWait; failures-- {
		wait *= 2
	}
	return min(wait, kumikoMaxWait)
}

// watchKumiko runs rounds until ctx ends. A failure is said once, when it
// starts, and once when it is over. It also ends when its own binary has been
// replaced, so the service restarts on the new one instead of running the old
// one for weeks.
func watchKumiko(ctx context.Context, executable string, round func() error, pause func(context.Context, time.Duration), stdout io.Writer) {
	started := executableStamp(executable)
	failures, last := 0, ""
	for ctx.Err() == nil {
		err := round()
		switch {
		case ctx.Err() != nil:
			return
		case errors.Is(err, errKumikoBusy):
			// Somebody ran --check by hand; it says nothing about Kumiko.
		case err != nil:
			failures++
			if err.Error() != last {
				last = err.Error()
				fmt.Fprintln(stdout, last)
			}
		case last != "":
			failures, last = 0, ""
			fmt.Fprintln(stdout, "Kumiko answers again")
		}
		if now := executableStamp(executable); now != "" && started != "" && now != started {
			fmt.Fprintln(stdout, "kizuna was updated; stopping so the service starts the new one")
			return
		}
		pause(ctx, kumikoWait(failures))
	}
}

func pauseFor(ctx context.Context, wait time.Duration) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// kumikoShare is what somebody asked this computer to show Kumiko.
type kumikoShare struct {
	agents        bool
	conversations bool
	name          string
}

func kumikoServiceUnit(executable, path, configHome, envFile, tokenEnv string, route kumikoRoute, share kumikoShare) string {
	options, description := "", ""
	if route.name != "" {
		options += " --as " + route.name
		description = " (" + route.name + ")"
	}
	for _, folder := range route.folders {
		options += fmt.Sprintf(` --folder "%s"`, systemdEscape(folder))
	}
	if share.agents {
		options += " --share"
	}
	if share.conversations {
		options += " --conversations"
	}
	if share.name != "" {
		options += fmt.Sprintf(` --name "%s"`, systemdEscape(share.name))
	}
	return fmt.Sprintf(`# Written by kizuna kumiko --install; kizuna kumiko --uninstall removes it.
[Unit]
Description=kizuna: this computer's agents and Kumiko%s
Documentation=https://github.com/masshirodev/kizuna/blob/main/doc/kumiko.md

[Service]
Type=simple
Environment="PATH=%s"
Environment="XDG_CONFIG_HOME=%s"
EnvironmentFile=%s
ExecStart="%s" kumiko --watch --url %s --token-env %s%s
Restart=always
RestartSec=15

[Install]
WantedBy=default.target
`, description, systemdEscape(path), systemdEscape(configHome), systemdEscape(envFile), systemdEscape(executable), route.base, tokenEnv, options)
}

func installKumikoService(route kumikoRoute, tokenEnv, envFile string, share kumikoShare, stdout io.Writer) error {
	if _, err := computerName(share.name); err != nil {
		return err
	}
	for _, folder := range route.folders {
		// A folder misspelt would share nothing, and say nothing about it.
		if info, err := os.Stat(folder); err != nil || !info.IsDir() {
			return fmt.Errorf("--folder %s is not a folder here", folder)
		}
	}
	var err error
	if envFile == "" {
		return fmt.Errorf("--install needs --env-file: a service has no shell to take %s from, so name the file that sets it", tokenEnv)
	}
	if envFile, err = filepath.Abs(envFile); err != nil {
		return err
	}
	if _, err := os.Stat(envFile); err != nil {
		return err
	}
	dir, err := watchdogUnitDir()
	if err != nil {
		return err
	}
	base, err := configBase()
	if err != nil {
		return err
	}
	unit := kumikoServiceUnit(aiExecutable(), os.Getenv("PATH"), base, envFile, tokenEnv, route, share)
	if err := writeFileAtomic(filepath.Join(dir, route.unit()+".service"), []byte(unit)); err != nil {
		return err
	}
	// restart, not `enable --now`: a second --install has to replace a
	// service that is already running with the old settings.
	for _, args := range [][]string{{"daemon-reload"}, {"enable", route.unit() + ".service"}, {"restart", route.unit() + ".service"}} {
		if err := systemctlUser(args...); err != nil {
			return err
		}
	}
	fmt.Fprintf(stdout, "installed %s.service in %s: it asks %s for new answers every %s\n", route.unit(), dir, route.base, kumikoInterval)
	if len(route.folders) > 0 {
		fmt.Fprintf(stdout, "only for the agents working in %s\n", strings.Join(route.folders, ", "))
	}
	switch {
	case share.conversations:
		fmt.Fprintln(stdout, "it also shows Kumiko what the agents here are doing, and what you and they write, and brings them what you write there; kizuna kumiko --print --conversations says what that is")
	case share.agents:
		fmt.Fprintln(stdout, "it also shows Kumiko what the agents here are doing, and brings them what you write there; kizuna kumiko --print says what that is")
	}
	fmt.Fprintf(stdout, "logs: journalctl --user -u %s.service\n", route.unit())
	return nil
}

func uninstallKumikoService(route kumikoRoute, stdout io.Writer) error {
	dir, err := watchdogUnitDir()
	if err != nil {
		return err
	}
	// Disabling a service that was never enabled fails; the file still goes.
	_ = systemctlUser("disable", "--now", route.unit()+".service")
	if err := os.Remove(filepath.Join(dir, route.unit()+".service")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := systemctlUser("daemon-reload"); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "removed %s.service; no agent is told about an answer from it until it is installed again\n", route.unit())
	return nil
}

// installedKumikoUnit is the unit the route's --install wrote, or nothing.
func installedKumikoUnit(route kumikoRoute) (string, bool) {
	dir, err := watchdogUnitDir()
	if err != nil {
		return "", false
	}
	data, err := os.ReadFile(filepath.Join(dir, route.unit()+".service"))
	return string(data), err == nil
}

var kumikoUnitURL = regexp.MustCompile(` kumiko --watch --url (\S+) `)

// --- the command ---------------------------------------------------------------

const kumikoUsage = `usage:
  kizuna kumiko --list [--as <name>] [--json]
                                     the asks agents here posted, and which wait
  kizuna kumiko --check [options]    ask Kumiko once, and tell who was answered
  kizuna kumiko --watch [options]    keep asking (the service runs this)
  kizuna kumiko --install --env-file <file> [options]
  kizuna kumiko --uninstall [--as <name>]
                                     the systemd user service
  kizuna kumiko --print [--conversations] [--name <name>] [--folder <dir>]...
                                     what --share would send, without sending it
options:
  --url <address>       which Kumiko (default https://kumiko.ink)
  --token-env <name>    the variable holding its API token (default KUMIKO_TOKEN)
  --share               with --watch or --install: also show Kumiko what the agents
                        here are doing, and bring them what you write to them
                        there (the token then needs to write to agent)
  --conversations       --share, and also what you and the agents write
  --name <name>         what to call this computer there (default its host name)
  --folder <dir>        only the agents working in this folder or below it; give
                        it again for another folder (default every agent)
  --as <name>           one of several services, each with its own Kumiko, token
                        and folders: kizuna-kumiko-<name>.service, and its own
                        place in that Kumiko (default the one service there was)`

func kumikoCommand(cfg Config, configPath string, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New(kumikoUsage)
	}
	rest, address, hasAddress, err := takeValueFlag(args[1:], "--url")
	if err != nil {
		return err
	}
	rest, tokenEnv, hasToken, err := takeValueFlag(rest, "--token-env")
	if err != nil {
		return err
	}
	rest, envFile, _, err := takeValueFlag(rest, "--env-file")
	if err != nil {
		return err
	}
	rest, name, _, err := takeValueFlag(rest, "--name")
	if err != nil {
		return err
	}
	rest, routeName, _, err := takeValueFlag(rest, "--as")
	if err != nil {
		return err
	}
	rest, folders, err := takeValueFlags(rest, "--folder")
	if err != nil {
		return err
	}
	rest, agents := takeFlag(rest, "--share")
	rest, conversations := takeFlag(rest, "--conversations")
	share := kumikoShare{agents: agents || conversations, conversations: conversations, name: name}
	rest, asJSON := takeFlag(rest, "--json")
	if len(rest) > 0 {
		return errors.New(kumikoUsage)
	}
	if !hasAddress {
		address = kumikoDefaultURL
	}
	if !hasToken {
		tokenEnv = kumikoDefaultToken
	}
	if !kumikoTokenName.MatchString(tokenEnv) {
		// Never echoed: the likeliest wrong value here is the token itself.
		return errors.New("--token-env takes the name of an environment variable, not the token")
	}
	if args[0] == "--list" && !hasAddress {
		// The service's own address, so the list is of the asks it claims.
		if name, err := newKumikoRoute(routeName, "", nil); err == nil {
			if unit, ok := installedKumikoUnit(name); ok {
				if found := kumikoUnitURL.FindStringSubmatch(unit); found != nil {
					address = found[1]
				}
			}
		}
	}
	route, err := newKumikoRoute(routeName, address, folders)
	if err != nil {
		return err
	}
	if len(folders) > 0 && (args[0] == "--list" || args[0] == "--uninstall") {
		return fmt.Errorf("%s takes no --folder: the service's are in its unit", args[0])
	}
	switch args[0] {
	case "--list":
		return kumikoList(route, stdout, asJSON, time.Now())
	case "--print":
		return printLive(cfg, route, liveKumikoProbe(), share, stdout)
	case "--install":
		return installKumikoService(route, tokenEnv, envFile, share, stdout)
	case "--uninstall":
		return uninstallKumikoService(route, stdout)
	case "--check":
		client, err := newKumikoClient(address, tokenEnv)
		if err != nil {
			return err
		}
		return kumikoRound(context.Background(), cfg, route, client, liveKumikoProbe(), stdout)
	case "--watch":
		client, err := newKumikoClient(address, tokenEnv)
		if err != nil {
			return err
		}
		executable, err := os.Executable()
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		// A profile added since the service started has agents too.
		current := func() Config {
			if fresh, err := loadConfig(configPath); err == nil {
				return fresh
			}
			return cfg
		}
		rounds := []func() error{func() error { return kumikoRound(ctx, current(), route, client, liveKumikoProbe(), stdout) }}
		if share.agents {
			sharer, err := newLiveSharer(route, client, liveKumikoProbe(), share)
			if err != nil {
				return err
			}
			rounds = append(rounds, func() error { return sharer.round(ctx, current(), stdout) })
		}
		// Each on its own, so a Kumiko that refuses one still gets the other.
		var watches sync.WaitGroup
		for _, round := range rounds {
			watches.Go(func() { watchKumiko(ctx, executable, round, pauseFor, stdout) })
		}
		watches.Wait()
		return nil
	}
	return errors.New(kumikoUsage)
}

func kumikoList(route kumikoRoute, stdout io.Writer, asJSON bool, now time.Time) error {
	state, err := readRouteState(route)
	if err != nil {
		return err
	}
	asks := make([]kumikoAsk, 0, len(state.Asks))
	for _, ask := range state.Asks {
		asks = append(asks, ask)
	}
	sort.Slice(asks, func(i, j int) bool { return asks[i].Posted.Before(asks[j].Posted) })
	if asJSON {
		data, err := json.MarshalIndent(asks, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, string(data))
		return err
	}
	if _, installed := installedKumikoUnit(route); !installed {
		install := "kizuna kumiko --install"
		if route.name != "" {
			install += " --as " + route.name
		}
		fmt.Fprintf(stdout, "%s.service is not installed, so nobody is told when an ask to %s is answered: %s\n", route.unit(), route.base, install)
	}
	if len(asks) == 0 {
		fmt.Fprintln(stdout, "no asks waiting")
		return nil
	}
	writer := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(writer, "ID\tPOSTED\tSTATE\tTITLE")
	for _, ask := range asks {
		standing := "waiting for an answer"
		if !ask.Answered.IsZero() {
			standing = ask.outcome() + ", its session is not running"
		}
		fmt.Fprintf(writer, "%s\t%s\t%s\t%s\n", ask.ID, watchdogAgo(ask.Posted, now), standing, watchdogEllipsis(ask.Title, 60))
	}
	return writer.Flush()
}
