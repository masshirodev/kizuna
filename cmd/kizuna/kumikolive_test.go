package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// takesPictures is a Kumiko that keeps every picture it was sent.
type takesPictures struct {
	status   int
	paths    []string
	pictures []sharedComputer
	// written is what waits for the sessions, or nothing for a Kumiko that does
	// not know of it, and reads how often it was asked.
	written *[]kumikoWritten
	reads   int
}

func (k *takesPictures) sharer(t *testing.T, peers *[]peer, now *time.Time) *liveSharer {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if k.status != 0 {
			w.WriteHeader(k.status)
			return
		}
		if r.Method == http.MethodGet {
			if k.reads++; k.written == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"messages": *k.written})
			return
		}
		body, _ := io.ReadAll(r.Body)
		var picture sharedComputer
		if err := json.Unmarshal(body, &picture); err != nil || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s %s sent %q (%v)", r.Method, r.URL.Path, body, err)
		}
		k.paths = append(k.paths, r.Method+" "+r.URL.Path)
		k.pictures = append(k.pictures, picture)
		fmt.Fprint(w, `{"computer":{}}`)
	}))
	t.Cleanup(server.Close)
	t.Setenv("TEST_KUMIKO_TOKEN", "wh_secret")
	client, err := newKumikoClient(server.URL, "TEST_KUMIKO_TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	probe := kumikoProbe{peers: func(Config) []peer { return *peers }, now: func() time.Time { return *now }}
	sharer, err := newLiveSharer(kumikoRoute{base: client.base}, client, probe, kumikoShare{agents: true, name: "workstation"})
	if err != nil {
		t.Fatal(err)
	}
	return sharer
}

func claudePeer(run, session, state string) peer {
	return peer{ID: "work/" + run, Profile: "work", Provider: "claude", Session: session, Title: "Title of " + session, State: state, lockDir: "/locks/" + run}
}

func TestThePictureIsSentWhenItChangesAndOnceAMinute(t *testing.T) {
	isolatePeers(t)
	kumiko := &takesPictures{}
	now := kumikoNow
	peers := []peer{claudePeer("run-1", "s1", "busy")}
	sharer := kumiko.sharer(t, &peers, &now)
	round := func(after time.Duration, want int) {
		t.Helper()
		now = now.Add(after)
		if err := sharer.round(context.Background(), Config{}, io.Discard); err != nil {
			t.Fatal(err)
		}
		if len(kumiko.pictures) != want {
			t.Fatalf("%d pictures sent, want %d", len(kumiko.pictures), want)
		}
	}
	round(0, 1)
	round(15*time.Second, 1)
	round(45*time.Second, 2)
	peers[0].State = "idle"
	round(15*time.Second, 3)
	// Its terminal closed: the picture simply no longer has it.
	peers = nil
	round(15*time.Second, 4)
	if last := kumiko.pictures[3]; last.Sessions == nil || len(last.Sessions) != 0 || last.Name != "workstation" {
		t.Fatalf("an empty computer is %+v", last)
	}
	if kumiko.paths[0] != "PUT /api/agent/computers/"+sharer.computer || !kumikoComputerID.MatchString(sharer.computer) {
		t.Fatalf("sent to %q", kumiko.paths[0])
	}
	// The same computer after a restart of the service.
	if again, err := kumikoComputer(kumikoRoute{}); err != nil || again != sharer.computer {
		t.Fatalf("the computer became %q (%v)", again, err)
	}
}

func TestAPictureThatWasRefusedIsSentAgain(t *testing.T) {
	isolatePeers(t)
	kumiko := &takesPictures{status: http.StatusNotFound}
	now := kumikoNow
	peers := []peer{claudePeer("run-1", "s1", "busy")}
	sharer := kumiko.sharer(t, &peers, &now)
	if err := sharer.round(context.Background(), Config{}, io.Discard); err == nil || !strings.Contains(err.Error(), "older than --share") {
		t.Fatalf("error = %v", err)
	}
	kumiko.status = http.StatusForbidden
	if err := sharer.round(context.Background(), Config{}, io.Discard); err == nil || !strings.Contains(err.Error(), "agent scope") {
		t.Fatalf("error = %v", err)
	}
	kumiko.status = 0
	if err := sharer.round(context.Background(), Config{}, io.Discard); err != nil || len(kumiko.pictures) != 1 {
		t.Fatalf("%d pictures (%v)", len(kumiko.pictures), err)
	}
}

func TestASessionIsNotClosedByALookThatFailed(t *testing.T) {
	peers := []peer{claudePeer("run-1", "s1", "busy"), claudePeer("run-2", "", "")}
	sharer := &liveSharer{}
	first := sharer.look(peers, nil).Sessions
	if len(first) != 1 || first[0].Key != "s1" {
		t.Fatalf("first look = %+v, want only the session whose conversation is known", first)
	}
	peers[0].Session, peers[0].State, peers[0].Title = "", "", ""
	if again := sharer.look(peers, nil).Sessions; !reflect.DeepEqual(again, first) {
		t.Fatalf("Claude did not answer and the session became %+v", again)
	}
	peers = peers[1:]
	if gone := sharer.look(peers, nil).Sessions; len(gone) != 0 {
		t.Fatalf("a closed session is still there: %+v", gone)
	}
}

func TestTheAsksAndTheLeadAreNamed(t *testing.T) {
	lead, worker := claudePeer("run-1", "s1", "idle"), claudePeer("run-2", "s2", "busy")
	worker.Lead, worker.Headless = lead.ID, true
	other := peer{ID: "code/run-3", Profile: "code", Provider: "opencode", Lead: "work/run-9"}
	sharer := &liveSharer{}
	asks := map[string]kumikoAsk{
		"ar_2": {ID: "ar_2", Session: "s1"},
		"ar_1": {ID: "ar_1", Session: "s1"},
		"ar_3": {ID: "ar_3", Session: "s1", Answered: kumikoNow},
		"ar_4": {ID: "ar_4", Session: "gone"},
		"ar_5": {ID: "ar_5", Peer: "code/run-3"},
	}
	got := sharer.look([]peer{lead, worker, other}, asks).Sessions
	if strings.Join(got[0].Asks, " ") != "ar_1 ar_2" || got[1].Asks != nil || strings.Join(got[2].Asks, " ") != "ar_5" {
		t.Fatalf("asks = %q, %q, %q", got[0].Asks, got[1].Asks, got[2].Asks)
	}
	if got[1].Lead != "s1" || !got[1].Headless || got[0].Lead != "" || got[2].Lead != "" {
		t.Fatalf("leads = %q, %q, %q", got[0].Lead, got[1].Lead, got[2].Lead)
	}
	// An agent that names no conversation goes by its instance, and says only
	// that it runs.
	if got[2].Key != "code/run-3" || got[2].Activity != "unknown" {
		t.Fatalf("the third is %+v", got[2])
	}
}

func TestDescribeLiveSaysWhatTheAgentIsDoing(t *testing.T) {
	at := time.UnixMilli(1798150000000)
	p := claudePeer("run-1", "s1", "idle")
	p.Goal = "Forms in a step"
	p.Started, p.Queue = at, "waiting push:kumiko@main (2nd); running heavy; waiting odd"
	p.activity = transcriptActivity{lastAt: at, lastLine: "Next: the phone page", step: liveStep{Kind: "edit"}}
	idle := describeLive(p, nil)
	if idle.Activity != "idle" || idle.Stopped != at.UnixMilli() || idle.Started != at.UnixMilli() || idle.Said != "Next: the phone page" || idle.Goal != p.Goal || idle.Step.Kind != "edit" {
		t.Fatalf("idle = %+v", idle)
	}
	if want := []liveQueue{{Name: "push:kumiko@main", Place: 2}, {Name: "heavy"}}; !reflect.DeepEqual(idle.Queue, want) {
		t.Fatalf("queues = %+v, want %+v", idle.Queue, want)
	}
	p.State = "busy"
	if busy := describeLive(p, nil); busy.Activity != "working" || busy.Stopped != 0 {
		t.Fatalf("busy = %+v", busy)
	}
	p.State, p.Prompt = "waiting", "permission prompt"
	if stuck := describeLive(p, nil); stuck.Activity != "prompt" || stuck.Prompt != "permission prompt" {
		t.Fatalf("stuck = %+v", stuck)
	}
}

func TestAStepNeverCarriesWhatItActsOn(t *testing.T) {
	cases := []struct {
		tool  string
		input map[string]any
		want  liveStep
	}{
		{"Bash", map[string]any{"command": "curl -H 'Bearer secret'", "description": "Call  the\nAPI"}, liveStep{"command", "Call the API"}},
		{"Bash", map[string]any{"command": "curl -H 'Bearer secret'"}, liveStep{"command", ""}},
		{"Edit", map[string]any{"file_path": "/home/me/secret.txt"}, liveStep{"edit", ""}},
		{"Grep", map[string]any{"pattern": "secret"}, liveStep{"read", ""}},
		{"WebFetch", map[string]any{"url": "https://example.com/?key=secret"}, liveStep{"web", ""}},
		{"Agent", map[string]any{"description": "Find the bug", "prompt": "secret"}, liveStep{"agents", "Find the bug"}},
		{"mcp__kizuna__send_message", map[string]any{"text": "secret"}, liveStep{"message", ""}},
		// Another tool's description is its input: here, a whole card.
		{"mcp__board__createCard", map[string]any{"description": "secret"}, liveStep{"tool", ""}},
		{"mcp__board__createCard", map[string]any{"description": 4}, liveStep{"tool", ""}},
	}
	for _, c := range cases {
		content, err := json.Marshal([]any{
			map[string]any{"type": "tool_use", "name": "Read", "input": map[string]any{}},
			map[string]any{"type": "tool_use", "name": c.tool, "input": c.input},
			map[string]any{"type": "text", "text": "after it"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := newestStep(content); got != c.want {
			t.Errorf("%s %v = %+v, want %+v", c.tool, c.input, got, c.want)
		}
	}
	if got := newestStep(json.RawMessage(`"plain"`)); got != (liveStep{}) {
		t.Fatalf("a string content is %+v", got)
	}
}

func TestTheLastLineOfAReportIsReadWithoutItsMarks(t *testing.T) {
	for text, want := range map[string]string{
		"Done.\n\n**Next:** the [phone page](https://x.dev)\n\n---\n": "Next: the phone page",
		"## Not checked\n- the `dark` theme":                          "the dark theme",
		"| a | b |\n|---|---|":                                        "a | b |",
		"```\n":                                                       "",
	} {
		content, _ := json.Marshal([]any{map[string]any{"type": "text", "text": text}, map[string]any{"type": "tool_use", "name": "Read"}})
		if got := newestLastLine(content); got != want {
			t.Errorf("%q ends %q, want %q", text, got, want)
		}
	}
	if got := newestLastLine(json.RawMessage(`"plain"`)); got != "" {
		t.Fatalf("a string content ends %q", got)
	}
	long, _ := json.Marshal([]any{map[string]any{"type": "text", "text": strings.Repeat("word ", 90)}})
	if got := []rune(newestLastLine(long)); len(got) > liveTextRunes {
		t.Fatalf("a long line is %d runes", len(got))
	}
}

func TestALongLineKeepsItsEnd(t *testing.T) {
	filler := strings.Repeat("Some more of it. ", 12)
	for text, want := range map[string]string{
		"Short.":                           "Short.",
		filler + "Not checked: the phone.": strings.Repeat("Some more of it. ", 2) + "Not checked: the phone.",
		"It said \"done.\" " + strings.Repeat("é", 50): strings.Repeat("é", 50),
		strings.Repeat("word ", 30) + "end":            "…" + strings.Repeat("word ", 11) + "end",
		strings.Repeat("x", 90):                        "…" + strings.Repeat("x", 59),
	} {
		if got := lineEnd(text, 60); got != want {
			t.Errorf("%q ends %q, want %q", text, got, want)
		}
	}
}

func TestSharingIsAskedForAndCanBeReadFirst(t *testing.T) {
	root := isolatePeers(t)
	original := systemctlUser
	systemctlUser = func(...string) error { return nil }
	t.Cleanup(func() { systemctlUser = original })
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := kumikoCommand(Config{}, "", args, &out)
		return out.String(), err
	}
	out, err := run("--print", "--name", "the big one")
	var picture sharedComputer
	if err != nil || json.Unmarshal([]byte(out), &picture) != nil || picture.Name != "the big one" || picture.Sessions == nil {
		t.Fatalf("printed %q (%v)", out, err)
	}
	if out, err := run("--print"); err != nil || strings.Contains(out, `"name": ""`) {
		t.Fatalf("without a name: %q (%v)", out, err)
	}
	if _, err := run("--print", "--name", `a"b`); err == nil {
		t.Fatal("a name with a quote was taken")
	}

	envFile := filepath.Join(root, "kumiko.env")
	if err := os.WriteFile(envFile, []byte("KUMIKO_TOKEN=wh_secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := run("--install", "--env-file", envFile, "--share", "--name", `a"b`); err == nil {
		t.Fatal("installed under a name with a quote")
	}
	out, err = run("--install", "--env-file", envFile, "--share", "--name", "100% mine")
	if err != nil || !strings.Contains(out, "kizuna kumiko --print") {
		t.Fatalf("install said %q (%v)", out, err)
	}
	unit, err := os.ReadFile(filepath.Join(root, "systemd", "user", "kizuna-kumiko.service"))
	if err != nil || !strings.Contains(string(unit), "--token-env KUMIKO_TOKEN --share --name \"100%% mine\"\n") {
		t.Fatalf("unit (%v):\n%s", err, unit)
	}
	// Asking for the conversations asks for the sessions they belong to.
	out, err = run("--install", "--env-file", envFile, "--conversations")
	if err != nil || !strings.Contains(out, "--print --conversations") {
		t.Fatalf("install said %q (%v)", out, err)
	}
	unit, _ = os.ReadFile(filepath.Join(root, "systemd", "user", "kizuna-kumiko.service"))
	if !strings.Contains(string(unit), " --share --conversations\n") {
		t.Fatalf("unit:\n%s", unit)
	}
}

func TestAWaitingClaudeSessionSaysWhatItWaitsFor(t *testing.T) {
	var agents []claudeAgent
	if err := json.Unmarshal([]byte(`[{"pid":7,"sessionId":"s1","name":"n","status":"waiting","waitingFor":"permission prompt"}]`), &agents); err != nil {
		t.Fatal(err)
	}
	if got := matchClaudeSession(agents, profileInstance{pid: 7}); got.status != "waiting" || got.prompt != "permission prompt" {
		t.Fatalf("session = %+v", got)
	}
}
