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

var talkAt = time.Date(2026, 12, 24, 20, 31, 0, 0, time.UTC)

// said is one transcript line, as Claude Code writes them.
func said(t *testing.T, fields map[string]any) string {
	t.Helper()
	fields["timestamp"] = talkAt.Format(time.RFC3339)
	line, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return string(line)
}

func prompt(t *testing.T, origin any, content any) string {
	fields := map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": content}}
	if origin != nil {
		fields["origin"] = origin
	}
	return said(t, fields)
}

func reply(t *testing.T, blocks ...any) string {
	return said(t, map[string]any{"type": "assistant", "message": map[string]any{"content": blocks}})
}

func tool(name string, input map[string]any) map[string]any {
	return map[string]any{"type": "tool_use", "name": name, "input": input}
}

func words(text string) map[string]any { return map[string]any{"type": "text", "text": text} }

var human = map[string]any{"kind": "human"}

func transcriptOf(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "talk.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func wholeTalk(t *testing.T, path string) []talkEntry {
	t.Helper()
	entries, to, err := readTalk(path, 0, talkRoundBytes)
	info, statErr := os.Stat(path)
	if err != nil || statErr != nil || to != info.Size() {
		t.Fatalf("read to %d (%v, %v)", to, err, statErr)
	}
	return entries
}

func TestOnlyAPromptMarkedAsTheUsersIsTheirs(t *testing.T) {
	inbox := renderMessages([]message{
		{From: "ultra/run-1", FromFolder: "/srv/kumiko", Sent: talkAt, Text: "I merged your branch.\n\nPull first."},
		{From: "a shell outside any agent", Sent: talkAt, Text: "Hello"},
		{From: kumikoSender, Kind: messageAnswer, Sent: talkAt, Text: "Answered: ar_1"},
		{From: kumikoSender, Kind: messageWritten, Sent: talkAt, Text: writtenNotice([]string{"am_1"})},
	})
	got := wholeTalk(t, transcriptOf(t,
		prompt(t, human, "Start with the desktop."),
		prompt(t, human, []any{words("the nav [Image #1] is on top of it[Image #2]"), map[string]any{"type": "image"}}),
		said(t, map[string]any{"type": "attachment", "attachment": map[string]any{"type": "queued_command", "prompt": "and the phone", "origin": human}}),
		prompt(t, map[string]any{"kind": "plugin", "name": "kizuna-inbox"}, inbox),
		said(t, map[string]any{"type": "attachment", "attachment": map[string]any{"type": "hook_additional_context", "content": []string{inbox}}}),
		// None of these is the user's, and none says whose it is.
		prompt(t, nil, "No mark at all"),
		prompt(t, map[string]any{"kind": "plugin", "name": "another", "asUser": true}, "Written by a plugin"),
		prompt(t, map[string]any{"kind": "task-notification"}, "<task-notification>"),
		said(t, map[string]any{"type": "attachment", "attachment": map[string]any{"type": "queued_command", "prompt": "a task", "origin": map[string]any{"kind": "task-notification"}}}),
		said(t, map[string]any{"type": "user", "isMeta": true, "origin": human, "message": map[string]any{"content": "a caveat"}}),
		said(t, map[string]any{"type": "user", "isCompactSummary": true, "origin": human, "message": map[string]any{"content": "a summary"}}),
		said(t, map[string]any{"type": "user", "isSidechain": true, "origin": human, "message": map[string]any{"content": "to a subagent"}}),
		prompt(t, human, "  "),
		// Typed at the prompt by kizuna, which Claude Code takes for the user.
		prompt(t, human, nudgeText(message{From: "ultra/run-1"})),
		prompt(t, human, nudgeText(message{Kind: messageAnswer})),
		prompt(t, human, nudgeText(message{Kind: messageWritten})),
		prompt(t, human, watchdogLine(watchdogEntry{Text: "carry on", Max: 4}, talkAt)),
		"not json at all",
	))
	at := talkAt.UnixMilli()
	merged := talkEntry{At: at, Who: talkOther, From: "ultra/run-1", Text: "I merged your branch.\n\nPull first."}
	hello := talkEntry{At: at, Who: talkOther, From: "a shell outside any agent", Text: "Hello"}
	want := []talkEntry{
		{At: at, Who: talkOwner, Text: "Start with the desktop."},
		{At: at, Who: talkOwner, Text: "the nav is on top of it", Pictures: 1},
		{At: at, Who: talkOwner, Text: "and the phone"},
		merged, hello, merged, hello,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("read\n%+v\nwant\n%+v", got, want)
	}
}

func TestAStepIsToldByItsKindAndRepeatsAreOne(t *testing.T) {
	path := transcriptOf(t,
		reply(t, words("On it."), tool("Edit", map[string]any{"file_path": "/home/me/private.txt"})),
		reply(t, tool("Write", map[string]any{"file_path": "/home/me/other.txt"})),
		reply(t, tool("Bash", map[string]any{"command": "deploy --password hunter2", "description": "Run the tests"})),
		reply(t, tool("Bash", map[string]any{"command": "cat ~/.env"})),
		reply(t, tool("mcp__lattice__getCard", map[string]any{"id": "c1"})),
		reply(t, tool("mcp__other", map[string]any{"target": 7})),
		reply(t, tool("mcp__kizuna__send_message", map[string]any{"target": "ultra/run-1", "text": "between us"})),
		reply(t, words("No response requested.")),
		reply(t, words("Done.\n\nNext: the phone.")),
	)
	entries := wholeTalk(t, path)
	nameAgents(entries, map[string]string{"ultra/run-1": "Merging the branches", "ultra/run-2": "Another"})
	at := talkAt.UnixMilli()
	want := []talkEntry{
		{At: at, Who: talkAgent, Text: "On it."},
		{At: at, Who: talkStep, Kind: "edit", Times: 2},
		{At: at, Who: talkStep, Kind: "command", Times: 1, Text: "Run the tests"},
		{At: at, Who: talkStep, Kind: "command", Times: 1},
		{At: at, Who: talkStep, Kind: "message", Times: 1, From: "Merging the branches"},
		{At: at, Who: talkAgent, Text: "Done.\n\nNext: the phone."},
	}
	if !reflect.DeepEqual(entries, want) {
		t.Fatalf("read\n%+v\nwant\n%+v", entries, want)
	}
	sent, _ := json.Marshal(entries)
	for _, private := range []string{"private.txt", "hunter2", ".env", "between us", "c1"} {
		if strings.Contains(string(sent), private) {
			t.Errorf("%q would leave the machine: %s", private, sent)
		}
	}
}

func TestReadingGoesOnWhereItStoppedAndWaitsForAWholeLine(t *testing.T) {
	first, second := prompt(t, human, "one"), prompt(t, human, "two")
	path := transcriptOf(t, first)
	half := len(second) / 2
	appendTo := func(text string) {
		t.Helper()
		file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if _, err := file.WriteString(text); err != nil {
			t.Fatal(err)
		}
	}
	entries, to, err := readTalk(path, 0, talkRoundBytes)
	if err != nil || len(entries) != 1 || to != int64(len(first)+1) {
		t.Fatalf("first = %+v to %d (%v)", entries, to, err)
	}
	appendTo(second[:half])
	if entries, again, err := readTalk(path, to, talkRoundBytes); err != nil || entries != nil || again != to {
		t.Fatalf("half a line gave %+v to %d (%v)", entries, again, err)
	}
	appendTo(second[half:] + "\n")
	entries, end, err := readTalk(path, to, talkRoundBytes)
	if err != nil || len(entries) != 1 || entries[0].Text != "two" {
		t.Fatalf("second = %+v (%v)", entries, err)
	}
	// Another file in its place is not sent as if it were new.
	if entries, to, err := readTalk(path, end+500, talkRoundBytes); err != nil || entries != nil || to != end {
		t.Fatalf("a shorter file gave %+v to %d (%v)", entries, to, err)
	}
	if _, to, err := readTalk(filepath.Join(t.TempDir(), "gone"), 7, talkRoundBytes); err == nil || to != 7 {
		t.Fatalf("a missing file read to %d (%v)", to, err)
	}
}

func TestALongTextIsCutAndABatchHasAnEnd(t *testing.T) {
	path := transcriptOf(t, prompt(t, human, strings.Repeat("log ", talkTextRunes)))
	if got := wholeTalk(t, path)[0]; !got.Cut || len([]rune(got.Text)) > talkTextRunes {
		t.Fatalf("cut %v at %d runes", got.Cut, len([]rune(got.Text)))
	}
	lines := make([]string, talkBatchEntries+5)
	for i := range lines {
		lines[i] = prompt(t, human, fmt.Sprintf("line %d", i))
	}
	path = transcriptOf(t, lines...)
	entries, to, err := readTalk(path, 0, talkRoundBytes)
	if err != nil || len(entries) != talkBatchEntries {
		t.Fatalf("a batch holds %d (%v)", len(entries), err)
	}
	if rest, _, _ := readTalk(path, to, talkRoundBytes); len(rest) != 5 {
		t.Fatalf("the next holds %d", len(rest))
	}
	if entries, _, _ := readTalk(path, 0, 1); len(entries) != 1 {
		t.Fatalf("a look with no room left read %d", len(entries))
	}
}

func TestSecretsAreMasked(t *testing.T) {
	// Put together here, so that no scanner takes this file for a leak.
	letters := strings.Repeat("aB3", 12)
	for text, want := range map[string]string{
		"push with ghp_" + letters + " now":                                      "push with [hidden] now",
		"wh_" + letters:                                                          "[hidden]",
		"sk-ant-" + letters + ".":                                                "[hidden].",
		"AKIA" + strings.Repeat("Z", 16):                                         "[hidden]",
		"eyJ" + letters + ".eyJ" + letters + "." + letters:                       "[hidden]",
		"-H 'Authorization: Bearer abcdefgh1234' https://x.dev":                  "-H 'Authorization: Bearer [hidden]' https://x.dev",
		"postgres://me:hunter22@db.local/kumiko":                                 "postgres://me:[hidden]@db.local/kumiko",
		"DB_PASSWORD=hunter22 yarn start":                                        "DB_PASSWORD=[hidden] yarn start",
		`"API_KEY": "hunter22"`:                                                  `"API_KEY": "[hidden]"`,
		"-----BEGIN PRIVATE KEY-----\nabc\ndef\n-----END PRIVATE KEY-----\nthen": "[hidden]\nthen",
		// Talk about secrets is not a secret.
		"TOKEN=$KUMIKO_TOKEN and the token: put it in the env file": "TOKEN=$KUMIKO_TOKEN and the token: put it in the env file",
		"https://github.com/masshirodev/kizuna/pull/81":             "https://github.com/masshirodev/kizuna/pull/81",
		"see src/lib/task-list.ts at 20:31":                         "see src/lib/task-list.ts at 20:31",
	} {
		if got := maskSecrets(text); got != want {
			t.Errorf("%q became %q, want %q", text, got, want)
		}
	}
}

// keepsTalk is a Kumiko that keeps conversations, and how far it has each.
type keepsTalk struct {
	at      map[string]int64
	batches []talkBatch
	stuck   bool
}

func (k *keepsTalk) sharer(t *testing.T, peers []peer) *liveSharer {
	t.Helper()
	isolatePeers(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			fmt.Fprint(w, `{"messages":[]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodPut {
			_ = json.NewEncoder(w).Encode(map[string]any{"conversations": k.at})
			return
		}
		var batch talkBatch
		if err := json.Unmarshal(body, &batch); err != nil || !strings.HasSuffix(r.URL.Path, "/conversation") {
			t.Errorf("%s %s sent %q (%v)", r.Method, r.URL.Path, body, err)
		}
		k.batches = append(k.batches, batch)
		if batch.From == k.at[batch.Session] && !k.stuck {
			k.at[batch.Session] = batch.To
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"to": k.at[batch.Session]})
	}))
	t.Cleanup(server.Close)
	t.Setenv("TEST_KUMIKO_TOKEN", "wh_secret")
	client, err := newKumikoClient(server.URL, "TEST_KUMIKO_TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	probe := kumikoProbe{peers: func(Config) []peer { return peers }, now: func() time.Time { return kumikoNow }}
	sharer, err := newLiveSharer(kumikoRoute{base: client.base}, client, probe, kumikoShare{agents: true, conversations: true, name: "workstation"})
	if err != nil {
		t.Fatal(err)
	}
	return sharer
}

func TestAConversationIsSentOnceFromWhereKumikoLeftOff(t *testing.T) {
	lines := []string{prompt(t, human, "old"), prompt(t, human, "new")}
	p := claudePeer("run-1", "s1", "busy")
	p.activity.path = transcriptOf(t, lines...)
	unknown := claudePeer("run-2", "s2", "busy")
	unknown.activity.path = p.activity.path
	kumiko := &keepsTalk{at: map[string]int64{"s1": int64(len(lines[0]) + 1)}}
	sharer := kumiko.sharer(t, []peer{p, unknown, {ID: "code/run-3", Provider: "opencode"}})
	for range 2 {
		if err := sharer.round(context.Background(), Config{}, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	// Once, and nothing of a session Kumiko did not name.
	if len(kumiko.batches) != 1 || kumiko.batches[0].Session != "s1" || len(kumiko.batches[0].Entries) != 1 || kumiko.batches[0].Entries[0].Text != "new" {
		t.Fatalf("sent %+v", kumiko.batches)
	}
}

func TestAKumikoThatDoesNotMoveIsNotAskedForever(t *testing.T) {
	p := claudePeer("run-1", "s1", "busy")
	p.activity.path = transcriptOf(t, prompt(t, human, "one"))
	kumiko := &keepsTalk{at: map[string]int64{"s1": 0}, stuck: true}
	if err := kumiko.sharer(t, []peer{p}).round(context.Background(), Config{}, io.Discard); err != nil || len(kumiko.batches) != 1 {
		t.Fatalf("%d batches (%v)", len(kumiko.batches), err)
	}
	// One that knows no conversations is sent none.
	older := &keepsTalk{}
	if err := older.sharer(t, []peer{p}).round(context.Background(), Config{}, io.Discard); err != nil || older.batches != nil {
		t.Fatalf("an older Kumiko was sent %+v (%v)", older.batches, err)
	}
}

func TestConversationsArePrintedWhole(t *testing.T) {
	isolatePeers(t)
	lines := make([]string, talkBatchEntries+1)
	for i := range lines {
		lines[i] = prompt(t, human, fmt.Sprintf("line %d", i))
	}
	p := claudePeer("run-1", "s1", "busy")
	p.activity.path = transcriptOf(t, lines...)
	probe := kumikoProbe{peers: func(Config) []peer { return []peer{p, claudePeer("run-2", "s2", "idle")} }}
	printed := func(share kumikoShare) (whole struct {
		sharedComputer
		Conversations []talkBatch `json:"conversations"`
	}) {
		var out bytes.Buffer
		if err := printLive(Config{}, kumikoRoute{}, probe, share, &out); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(out.Bytes(), &whole); err != nil {
			t.Fatal(err)
		}
		return whole
	}
	all := printed(kumikoShare{conversations: true, name: "here"})
	if !all.Talks || !all.Delivers {
		t.Fatal("the picture does not say what this computer does")
	}
	if all.Name != "here" || len(all.Sessions) != 2 || len(all.Conversations) != 1 || len(all.Conversations[0].Entries) != talkBatchEntries+1 {
		t.Fatalf("printed %d sessions and %d conversations", len(all.Sessions), len(all.Conversations))
	}
	if less := printed(kumikoShare{}); less.Conversations != nil || less.Talks {
		t.Fatal("printed what was said without being asked to")
	}
}
