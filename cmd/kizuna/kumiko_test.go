package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var kumikoNow = time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC)

// fakeKumiko serves the two reads the listener makes, the way the real API
// answers them, and keeps what it was asked.
type fakeKumiko struct {
	answers  []kumikoAnswer
	standing map[string]string // id -> the ask's JSON
	fail     int
	asked    []string
	tokens   []string
}

func (f *fakeKumiko) client(t *testing.T) kumikoClient {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.asked = append(f.asked, r.URL.RequestURI())
		f.tokens = append(f.tokens, r.Header.Get("Authorization"))
		if f.fail != 0 {
			w.WriteHeader(f.fail)
			fmt.Fprint(w, `{"error":{"code":"token_revoked","message":"no"}}`)
			return
		}
		if id, ok := strings.CutPrefix(r.URL.Path, "/api/agent/requests/"); ok {
			body, known := f.standing[id]
			if !known {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			fmt.Fprintf(w, `{"request":%s}`, body)
			return
		}
		// The cursor is the number of answers already returned.
		from := 0
		fmt.Sscanf(r.URL.Query().Get("since"), "%d", &from)
		to := min(len(f.answers), from+kumikoPage)
		cursor := fmt.Sprint(to)
		if to == 0 {
			cursor = r.URL.Query().Get("since")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"requests": f.answers[from:to], "cursor": cursor})
	}))
	t.Cleanup(server.Close)
	t.Setenv("TEST_KUMIKO_TOKEN", "wh_secret")
	client, err := newKumikoClient(server.URL, "TEST_KUMIKO_TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func answered(id, title, session string, at time.Time) kumikoAnswer {
	answer := kumikoAnswer{ID: id, Title: title, AnsweredAt: at.UnixMilli()}
	answer.Session = &struct {
		Name string `json:"name"`
	}{Name: session}
	return answer
}

// postHook is the PostToolUse input Claude Code sends after an ask is posted.
func postHook(t *testing.T, session, id, title, agentID string) string {
	t.Helper()
	reply, _ := json.Marshal(map[string]any{"status": 200, "data": map[string]any{"request": map[string]any{"id": id, "title": title, "body": "about ar_other"}}})
	input, err := json.Marshal(map[string]any{
		"hook_event_name": "PostToolUse", "session_id": session, "agent_id": agentID,
		"tool_name": "mcp__lattice__postAgentRequests", "tool_input": map[string]any{"body": map[string]any{}},
		"tool_response": []map[string]any{{"type": "text", "text": string(reply)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(input)
}

func runHook(lockDir, input string) string {
	var out bytes.Buffer
	writeHookResponse(lockDir, strings.NewReader(input), &out)
	return out.String()
}

func kumikoAsks(t *testing.T) map[string]kumikoAsk {
	t.Helper()
	state, err := readKumikoState()
	if err != nil {
		t.Fatal(err)
	}
	return state.Asks
}

func storeAsk(t *testing.T, ask kumikoAsk) {
	t.Helper()
	if err := updateKumikoState(func(state *kumikoState) { state.Asks[ask.ID] = ask }); err != nil {
		t.Fatal(err)
	}
}

func kumikoTestRound(t *testing.T, client kumikoClient, peers []peer, now time.Time) string {
	t.Helper()
	var out bytes.Buffer
	probe := kumikoProbe{peers: func(Config) []peer { return peers }, now: func() time.Time { return now }}
	if err := kumikoRound(context.Background(), watchdogCfg, kumikoRoute{base: client.base}, client, probe, &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestAnAnswerReachesTheSessionThatAsked(t *testing.T) {
	isolatePeers(t)
	asker, other := t.TempDir(), t.TempDir()
	if out := runHook(asker, postHook(t, "s-asker", "ar_1", "Deploy?", "")); out != "" {
		t.Fatalf("recording an ask must say nothing, got %q", out)
	}
	fake := &fakeKumiko{}
	client := fake.client(t)
	peers := []peer{
		{ID: "max/run-2", Session: "s-other", lockDir: other, Delivery: "mod"},
		{ID: "max/run-1", Session: "s-asker", lockDir: asker, Delivery: "mod"},
	}
	kumikoTestRound(t, client, peers, time.Now())
	if len(inboxMessages(asker)) != 0 {
		t.Fatal("told before the user answered")
	}

	fake.answers = []kumikoAnswer{answered("ar_1", "Deploy?", "kumiko/deploy", kumikoNow)}
	out := kumikoTestRound(t, client, peers, time.Now())
	messages := inboxMessages(asker)
	if len(messages) != 1 || len(inboxMessages(other)) != 0 {
		t.Fatalf("asker has %d messages, the other %d; log %q", len(messages), len(inboxMessages(other)), out)
	}
	text := renderMessages(messages)
	for _, want := range []string{"news of a request you posted in Kumiko", `ar_1 ("Deploy?")`, "getAgentRequestsById", "postAgentRequestsByIdAck", "carries no answer"} {
		if !strings.Contains(text, want) {
			t.Errorf("notice lacks %q:\n%s", want, text)
		}
	}
	for _, never := range []string{"not from the user", "kizuna send"} {
		if strings.Contains(text, never) {
			t.Errorf("a notice is not a colleague's message, but says %q:\n%s", never, text)
		}
	}
	if len(kumikoAsks(t)) != 0 {
		t.Fatalf("the ask is still remembered: %v", kumikoAsks(t))
	}
	kumikoTestRound(t, client, peers, time.Now())
	if len(inboxMessages(asker)) != 1 {
		t.Fatal("the same answer was told twice")
	}
	for _, token := range fake.tokens {
		if token != "Bearer wh_secret" {
			t.Fatalf("authorization = %q", token)
		}
	}
}

func TestAnAskASubagentPostedIsTheSessions(t *testing.T) {
	isolatePeers(t)
	lockDir := t.TempDir()
	runHook(lockDir, postHook(t, "s1", "ar_sub", "Which one?", "agent-7"))
	if ask := kumikoAsks(t)["ar_sub"]; ask.Session != "s1" || ask.LockDir != lockDir || ask.Title != "Which one?" {
		t.Fatalf("recorded %+v", ask)
	}
}

func TestTheHookRecordsOnlyAsks(t *testing.T) {
	isolatePeers(t)
	lockDir := t.TempDir()
	for name, input := range map[string]string{
		"another tool":       strings.Replace(postHook(t, "s", "ar_1", "x", ""), "postAgentRequests", "getAgentRequestsById", 1),
		"not an MCP tool":    strings.Replace(postHook(t, "s", "ar_1", "x", ""), "mcp__lattice__", "", 1),
		"a refused call":     `{"hook_event_name":"PostToolUse","tool_name":"mcp__lattice__postAgentRequests","tool_response":"Error: 400"}`,
		"an odd id":          postHook(t, "s", "../../x", "x", ""),
		"another event":      strings.Replace(postHook(t, "s", "ar_1", "x", ""), `"PostToolUse"`, `"Stop"`, 1),
		"no response at all": `{"hook_event_name":"PostToolUse","tool_name":"mcp__lattice__postAgentRequests"}`,
	} {
		if runHook(lockDir, input); len(kumikoAsks(t)) != 0 {
			t.Fatalf("%s was recorded: %v", name, kumikoAsks(t))
		}
	}
	runHook("", postHook(t, "s", "ar_1", "x", ""))
	if len(kumikoAsks(t)) != 0 {
		t.Fatal("recorded for a session kizuna did not launch, which it cannot reach")
	}
}

func TestAnAskTheAgentSettledIsForgotten(t *testing.T) {
	isolatePeers(t)
	lockDir := t.TempDir()
	for _, tool := range []string{"postAgentRequestsByIdAck", "postAgentRequestsByIdWithdraw"} {
		runHook(lockDir, postHook(t, "s", "ar_1", "x", ""))
		runHook(lockDir, postHook(t, "s", "ar_2", "y", ""))
		runHook(lockDir, `{"hook_event_name":"PostToolUse","tool_name":"mcp__lattice__`+tool+`","tool_input":{"id":"ar_1"},"tool_response":[]}`)
		asks := kumikoAsks(t)
		if _, still := asks["ar_1"]; still || asks["ar_2"].ID == "" {
			t.Fatalf("after %s: %v", tool, asks)
		}
	}
}

func TestMCPResponseTextReadsEveryShape(t *testing.T) {
	for raw, want := range map[string]string{
		`"plain"`: "plain",
		`[{"type":"text","text":"a"},{"type":"text","text":"b"}]`: "ab",
		`{"content":[{"type":"text","text":"c"}]}`:                "c",
		`{"other":1}`: "",
		`7`:           "",
	} {
		if got := mcpResponseText(json.RawMessage(raw)); got != want {
			t.Errorf("%s = %q, want %q", raw, got, want)
		}
	}
}

func TestFindAskerFollowsTheConversationThenTheInstance(t *testing.T) {
	ask := kumikoAsk{Session: "s1", LockDir: "/run/a", Posted: kumikoNow}
	before, after := kumikoNow.Add(-time.Hour), kumikoNow.Add(time.Hour)
	for name, c := range map[string]struct {
		ask   kumikoAsk
		peers []peer
		want  string
	}{
		"resumed in another account": {ask, []peer{{ID: "max/run-1", lockDir: "/run/a", Started: before}, {ID: "ultra/run-9", Session: "s1", lockDir: "/run/b", Started: after}}, "ultra/run-9"},
		"cleared since":              {ask, []peer{{ID: "max/run-1", Session: "s2", lockDir: "/run/a", Started: before}}, "max/run-1"},
		"a later run in its place":   {ask, []peer{{ID: "max", Session: "s3", lockDir: "/run/a", Started: after}}, ""},
		"by its kizuna id":           {kumikoAsk{Peer: "opencode/run-3"}, []peer{{ID: "opencode/run-3"}}, "opencode/run-3"},
		"an unknown session":         {kumikoAsk{LockDir: "/run/z"}, []peer{{ID: "max/run-1"}}, ""},
	} {
		p, ok := findAsker(c.peers, c.ask)
		if p.ID != c.want || ok != (c.want != "") {
			t.Errorf("%s: found %q (%v), want %q", name, p.ID, ok, c.want)
		}
	}
}

func TestAnAnswerWaitsForItsSessionToComeBack(t *testing.T) {
	isolatePeers(t)
	lockDir := t.TempDir()
	posted := kumikoNow.Add(-time.Minute)
	storeAsk(t, kumikoAsk{ID: "ar_1", Title: "Which?", Session: "s1", Posted: posted})
	fake := &fakeKumiko{
		answers:  []kumikoAnswer{answered("ar_1", "Which?", "x", kumikoNow)},
		standing: map[string]string{"ar_1": `{"status":"answered","acknowledgedAt":null}`},
	}
	client := fake.client(t)
	back := []peer{{ID: "max/run-5", Session: "s1", lockDir: lockDir, Delivery: "mod"}}

	if out := kumikoTestRound(t, client, nil, kumikoNow); !strings.Contains(out, "not running") {
		t.Fatalf("log = %q", out)
	}
	// Within the retry time nobody is asked what they have open.
	kumikoTestRound(t, client, back, kumikoNow.Add(time.Minute))
	if len(inboxMessages(lockDir)) != 0 {
		t.Fatal("tried again before the retry time")
	}
	kumikoTestRound(t, client, back, kumikoNow.Add(kumikoRetry))
	if len(inboxMessages(lockDir)) != 1 || len(kumikoAsks(t)) != 0 {
		t.Fatalf("messages %d, asks %v", len(inboxMessages(lockDir)), kumikoAsks(t))
	}
}

func TestALateAnswerAlreadyCollectedIsNotTold(t *testing.T) {
	isolatePeers(t)
	lockDir := t.TempDir()
	back := []peer{{ID: "max/run-5", Session: "s1", lockDir: lockDir, Delivery: "mod"}}
	tried := kumikoNow.Add(-time.Hour)
	fake := &fakeKumiko{standing: map[string]string{"ar_1": `{"status":"answered","acknowledgedAt":1}`}}
	client := fake.client(t)
	storeAsk(t, kumikoAsk{ID: "ar_1", Session: "s1", Posted: tried, Answered: tried, Tried: tried})
	storeAsk(t, kumikoAsk{ID: "ar_gone", Session: "s1", Posted: tried, Answered: tried, Tried: tried})
	kumikoTestRound(t, client, back, kumikoNow)
	if len(inboxMessages(lockDir)) != 0 || len(kumikoAsks(t)) != 0 {
		t.Fatalf("messages %d, asks %v", len(inboxMessages(lockDir)), kumikoAsks(t))
	}
}

func TestACancelledAskIsNews(t *testing.T) {
	isolatePeers(t)
	lockDir := t.TempDir()
	peers := []peer{{ID: "max/run-1", Session: "s1", lockDir: lockDir, Delivery: "mod"}}
	fake := &fakeKumiko{standing: map[string]string{
		"ar_open":      `{"status":"open","acknowledgedAt":null}`,
		"ar_expired":   `{"status":"expired","acknowledgedAt":null}`,
		"ar_cancelled": `{"status":"cancelled","acknowledgedAt":null}`,
		"ar_withdrawn": `{"status":"withdrawn","acknowledgedAt":null}`,
		"ar_read":      `{"status":"answered","acknowledgedAt":5}`,
	}}
	client := fake.client(t)
	for id := range fake.standing {
		storeAsk(t, kumikoAsk{ID: id, Title: id, Session: "s1", Posted: kumikoNow})
	}
	kumikoTestRound(t, client, peers, kumikoNow.Add(time.Minute))
	if len(fake.asked) != 1 {
		t.Fatalf("read asks one by one too soon: %q", fake.asked)
	}
	kumikoTestRound(t, client, peers, kumikoNow.Add(kumikoLook))
	messages := inboxMessages(lockDir)
	if len(messages) != 1 || !strings.Contains(messages[0].Text, "Cancelled: ar_cancelled") || !strings.Contains(messages[0].Text, "not a No") {
		t.Fatalf("messages = %+v", messages)
	}
	asks := kumikoAsks(t)
	if len(asks) != 2 || asks["ar_open"].Looked.IsZero() || asks["ar_expired"].Looked.IsZero() {
		t.Fatalf("still remembered: %v", asks)
	}
}

func TestOldAsksAreForgotten(t *testing.T) {
	isolatePeers(t)
	client := (&fakeKumiko{}).client(t)
	storeAsk(t, kumikoAsk{ID: "ar_old", Posted: kumikoNow.Add(-kumikoAskKeep - time.Hour)})
	storeAsk(t, kumikoAsk{ID: "ar_undelivered", Posted: kumikoNow.Add(-kumikoAnswerKeep), Answered: kumikoNow.Add(-kumikoAnswerKeep - time.Hour)})
	storeAsk(t, kumikoAsk{ID: "ar_new", Posted: kumikoNow})
	kumikoTestRound(t, client, nil, kumikoNow)
	if asks := kumikoAsks(t); len(asks) != 1 || asks["ar_new"].ID == "" {
		t.Fatalf("remembered: %v", asks)
	}
}

func TestAnUnrecordedAskIsToldOnlyByAKizunaID(t *testing.T) {
	isolatePeers(t)
	lockDir := t.TempDir()
	peers := []peer{{ID: "max/run-1", lockDir: lockDir, Delivery: "mod"}}
	fake := &fakeKumiko{}
	for _, name := range []string{"kumiko/deploy-v1", "max/deploy", "kumiko/run-1", ""} {
		fake.answers = append(fake.answers, answered("ar_x", "x", name, kumikoNow))
	}
	fake.answers = append(fake.answers, kumikoAnswer{ID: "ar_none", AnsweredAt: 1}, answered("ar_1", "Mine", "max/run-1", kumikoNow))
	client := fake.client(t)
	kumikoTestRound(t, client, peers, kumikoNow)
	messages := inboxMessages(lockDir)
	if len(messages) != 1 || !strings.Contains(messages[0].Text, "ar_1") || len(kumikoAsks(t)) != 0 {
		t.Fatalf("messages = %+v, asks = %v", messages, kumikoAsks(t))
	}
}

func TestARoundReadsEveryPageAndKeepsTheCursor(t *testing.T) {
	isolatePeers(t)
	fake := &fakeKumiko{}
	for i := range kumikoPage + 3 {
		fake.answers = append(fake.answers, answered(fmt.Sprintf("ar_%d", i), "x", "someone", kumikoNow))
	}
	client := fake.client(t)
	kumikoTestRound(t, client, nil, kumikoNow)
	state, err := readKumikoState()
	if err != nil || state.Cursor != fmt.Sprint(kumikoPage+3) || len(fake.asked) != 2 {
		t.Fatalf("cursor %q after %d reads (%v)", state.Cursor, len(fake.asked), err)
	}
}

func TestARefusalSaysWhatToCheckAndKeepsTheToken(t *testing.T) {
	isolatePeers(t)
	fake := &fakeKumiko{fail: http.StatusUnauthorized}
	client := fake.client(t)
	storeAsk(t, kumikoAsk{ID: "ar_1", Session: "s1", Posted: kumikoNow})
	err := kumikoRound(context.Background(), watchdogCfg, kumikoRoute{base: client.base}, client, kumikoProbe{now: func() time.Time { return kumikoNow }}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "401 token_revoked") || !strings.Contains(err.Error(), "check the token") || strings.Contains(err.Error(), "wh_secret") {
		t.Fatalf("error = %v", err)
	}
	if len(kumikoAsks(t)) != 1 {
		t.Fatal("a refusal lost an ask")
	}
}

func TestARedirectIsNotFollowed(t *testing.T) {
	reached := false
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer elsewhere.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL, http.StatusSeeOther)
	}))
	defer server.Close()
	t.Setenv("TEST_KUMIKO_TOKEN", "wh_secret")
	client, err := newKumikoClient(server.URL, "TEST_KUMIKO_TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.answeredSince(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "303") || reached {
		t.Fatalf("error = %v, followed = %v", err, reached)
	}
}

func TestSomethingThatIsNotKumikoIsSaid(t *testing.T) {
	body := "<html>"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body) }))
	t.Setenv("TEST_KUMIKO_TOKEN", "x")
	client, err := newKumikoClient(server.URL, "TEST_KUMIKO_TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	for _, body = range []string{"<html>", "{}"} {
		if _, _, err := client.answeredSince(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "did not answer as Kumiko") {
			t.Fatalf("%q: error = %v", body, err)
		}
	}
	server.Close()
	if _, _, err := client.answeredSince(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "could not be reached") {
		t.Fatalf("error = %v", err)
	}
}

func TestTheTokenOnlyGoesToAnEncryptedAddress(t *testing.T) {
	for address, want := range map[string]string{
		"https://kumiko.example.com/":  "https://kumiko.example.com",
		"https://kumiko.ink/agent?x=1": "https://kumiko.ink",
		"http://localhost:42137":       "http://localhost:42137",
		"http://127.0.0.1:42137":       "http://127.0.0.1:42137",
		"http://kumiko.ink":            "",
		"http://localhost.evil.com":    "",
		"https://me:pw@kumiko.ink":     "",
		"kumiko.ink":                   "",
		"ftp://kumiko.ink":             "",
		"https://a$HOME.b":             "",
	} {
		got, err := kumikoBase(address)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%s = %q (%v), want %q", address, got, err, want)
		}
	}
	t.Setenv("TEST_KUMIKO_TOKEN", "")
	if _, err := newKumikoClient("https://kumiko.ink", "TEST_KUMIKO_TOKEN"); err == nil || !strings.Contains(err.Error(), "TEST_KUMIKO_TOKEN is not set") {
		t.Fatalf("error = %v", err)
	}
}

func TestAnIdleAgentWithNoModIsToldInKumikosName(t *testing.T) {
	notice := nudgeText(message{From: kumikoSender, Kind: messageAnswer})
	if !strings.Contains(notice, "Kumiko") || strings.Contains(notice, "Another agent") || strings.Contains(notice, "\n") {
		t.Fatalf("nudge = %q", notice)
	}
	if other := nudgeText(message{From: "max/run-1"}); !strings.Contains(other, "Another agent (max/run-1)") {
		t.Fatalf("nudge = %q", other)
	}
}

func TestTheWatchSaysAFailureOnceAndBacksOff(t *testing.T) {
	results := []error{errors.New("down"), errors.New("down"), errKumikoBusy, errors.New("refused"), nil, nil}
	ctx, cancel := context.WithCancel(context.Background())
	var waits []time.Duration
	var out bytes.Buffer
	watchKumiko(ctx, "", func() error {
		err := results[0]
		results = results[1:]
		return err
	}, func(_ context.Context, wait time.Duration) {
		waits = append(waits, wait)
		if len(results) == 0 {
			cancel()
		}
	}, &out)
	if out.String() != "down\nrefused\nKumiko answers again\n" {
		t.Fatalf("log = %q", out.String())
	}
	want := []time.Duration{2 * kumikoInterval, 4 * kumikoInterval, 4 * kumikoInterval, 8 * kumikoInterval, kumikoInterval, kumikoInterval}
	if fmt.Sprint(waits) != fmt.Sprint(want) {
		t.Fatalf("waits = %v, want %v", waits, want)
	}
	if kumikoWait(50) != kumikoMaxWait {
		t.Fatalf("wait after 50 failures = %v", kumikoWait(50))
	}
}

func TestTheWatchEndsWhenKizunaIsReplaced(t *testing.T) {
	executable := filepath.Join(t.TempDir(), "kizuna")
	if err := os.WriteFile(executable, []byte("old"), 0700); err != nil {
		t.Fatal(err)
	}
	rounds := 0
	var out bytes.Buffer
	watchKumiko(context.Background(), executable, func() error {
		rounds++
		switch rounds {
		case 2:
			// Half way through an install the file is missing.
			_ = os.Remove(executable)
		case 3:
			_ = os.WriteFile(executable, []byte("newer"), 0700)
		}
		return nil
	}, func(context.Context, time.Duration) {}, &out)
	if rounds != 3 || !strings.Contains(out.String(), "was updated") {
		t.Fatalf("ended after %d rounds: %q", rounds, out.String())
	}
}

func TestPauseForEndsWithTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	pauseFor(ctx, time.Hour)
	pauseFor(context.Background(), time.Millisecond)
	if time.Since(start) > 10*time.Second {
		t.Fatal("the pause outlived its context")
	}
}

func TestARoundLeavesWhileAnotherRuns(t *testing.T) {
	isolatePeers(t)
	client := (&fakeKumiko{}).client(t)
	err := withKumikoLock(kumikoRoundLockFile, false, func(string) error {
		return kumikoRound(context.Background(), watchdogCfg, kumikoRoute{base: client.base}, client, liveKumikoProbe(), &bytes.Buffer{})
	})
	if !errors.Is(err, errKumikoBusy) {
		t.Fatalf("error = %v", err)
	}
}

func TestKumikoInstallAndUninstall(t *testing.T) {
	root := isolatePeers(t)
	var calls []string
	original := systemctlUser
	systemctlUser = func(args ...string) error { calls = append(calls, strings.Join(args, " ")); return nil }
	t.Cleanup(func() { systemctlUser = original })
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := kumikoCommand(watchdogCfg, "", args, &out)
		return out.String(), err
	}

	if _, err := run("--install"); err == nil || !strings.Contains(err.Error(), "--env-file") {
		t.Fatalf("error = %v", err)
	}
	if _, err := run("--install", "--env-file", filepath.Join(root, "missing")); err == nil {
		t.Fatal("installed with a token file that does not exist")
	}
	if _, err := run("--install", "--env-file", root, "--url", "http://kumiko.ink"); err == nil {
		t.Fatal("installed with an unencrypted address")
	}
	if len(calls) != 0 {
		t.Fatalf("a refused install ran %q", calls)
	}
	envFile := filepath.Join(root, "50%.env")
	if err := os.WriteFile(envFile, []byte("TOKEN=wh_secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := run("--install", "--env-file", envFile, "--url", "https://kumiko.example.com", "--token-env", "TOKEN"); err != nil {
		t.Fatal(err)
	}
	unitPath := filepath.Join(root, "systemd", "user", "kizuna-kumiko.service")
	unit, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"50%%.env", "kumiko --watch --url https://kumiko.example.com --token-env TOKEN\n", "Restart=always"} {
		if !strings.Contains(string(unit), want) {
			t.Errorf("unit lacks %q:\n%s", want, unit)
		}
	}
	if strings.Contains(string(unit), "wh_secret") {
		t.Fatal("the unit holds the token")
	}
	if strings.Join(calls, "; ") != "daemon-reload; enable kizuna-kumiko.service; restart kizuna-kumiko.service" {
		t.Fatalf("systemctl calls = %q", calls)
	}
	calls = nil
	if _, err := run("--uninstall"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(unitPath); !errors.Is(err, os.ErrNotExist) || strings.Join(calls, "; ") != "disable --now kizuna-kumiko.service; daemon-reload" {
		t.Fatalf("after uninstall: %v, calls %q", err, calls)
	}
}

func TestKumikoCommandRefusesWhatItCannotRead(t *testing.T) {
	isolatePeers(t)
	for _, args := range [][]string{nil, {"--nope"}, {"--list", "extra"}, {"--check", "--url"}, {"--check", "--token-env"}, {"--install", "--env-file"}, {"--check", "--url", "nowhere"}, {"--watch", "--url", "nowhere"}} {
		if err := kumikoCommand(watchdogCfg, "", args, &bytes.Buffer{}); err == nil {
			t.Errorf("%q was accepted", args)
		}
	}
	err := kumikoCommand(watchdogCfg, "", []string{"--check", "--token-env", "wh_abc-123"}, &bytes.Buffer{})
	if err == nil || strings.Contains(err.Error(), "wh_abc") {
		t.Fatalf("a token given as the name must be refused and not repeated: %v", err)
	}
}

func TestKumikoCheckAndList(t *testing.T) {
	isolatePeers(t)
	fake := &fakeKumiko{}
	client := fake.client(t)
	run := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := kumikoCommand(Config{}, "", args, &out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if out := run("--list"); !strings.Contains(out, "not installed") || !strings.Contains(out, "no asks waiting") {
		t.Fatalf("empty list = %q", out)
	}
	now := time.Now()
	storeAsk(t, kumikoAsk{ID: "ar_1", Title: "Deploy?", Session: "s1", Posted: now.Add(-time.Hour)})
	storeAsk(t, kumikoAsk{ID: "ar_2", Title: "Which?", Session: "s1", Posted: now})
	fake.answers = []kumikoAnswer{answered("ar_2", "Which?", "x", now)}
	fake.standing = map[string]string{"ar_1": `{"status":"open"}`}
	run("--check", "--url", client.base, "--token-env", "TEST_KUMIKO_TOKEN")
	out := run("--list")
	if !strings.Contains(out, "waiting for an answer") || !strings.Contains(out, "answered, its session is not running") || strings.Index(out, "ar_1") > strings.Index(out, "ar_2") {
		t.Fatalf("list = %q", out)
	}
	var listed []kumikoAsk
	if err := json.Unmarshal([]byte(run("--list", "--json")), &listed); err != nil || len(listed) != 2 || listed[1].Answered.IsZero() {
		t.Fatalf("listed %+v (%v)", listed, err)
	}
}
