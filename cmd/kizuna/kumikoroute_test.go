package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func mustRoute(t *testing.T, name, address string, folders ...string) kumikoRoute {
	t.Helper()
	route, err := newKumikoRoute(name, address, folders)
	if err != nil {
		t.Fatal(err)
	}
	return route
}

func TestAFolderHoldsWhatIsBelowItAndNothingBeside(t *testing.T) {
	home := fakeHome(t)
	route := mustRoute(t, "personal", "https://kumiko.ink", "~/personal")
	if route.folders[0] != filepath.Join(home, "personal") {
		t.Fatalf("~ was not resolved: %q", route.folders)
	}
	for folder, want := range map[string]bool{
		filepath.Join(home, "personal"):                   true,
		filepath.Join(home, "personal", "kizuna"):         true,
		filepath.Join(home, "personal", "a", "..", "b"):   true,
		filepath.Join(home, "personalx"):                  false,
		filepath.Join(home, "personal", "..", "projects"): false,
		home:                false,
		"":                  false,
		"relative/personal": false,
	} {
		if got := route.covers(peer{Folder: folder}); got != want {
			t.Errorf("%q covered = %v, want %v", folder, got, want)
		}
	}
	// Where it works now decides, and where it was launched only stands in.
	moved := peer{Folder: filepath.Join(home, "projects", "x"), LaunchFolder: filepath.Join(home, "personal")}
	if route.covers(moved) || !route.covers(peer{LaunchFolder: filepath.Join(home, "personal", "y")}) {
		t.Fatal("the working folder is Folder, then LaunchFolder")
	}
	// No folder is every agent, the one with no folder at all included.
	if all := mustRoute(t, "", "https://kumiko.ink"); !all.covers(peer{}) || len(all.scope([]peer{{}, {}})) != 2 {
		t.Fatal("a route without folders left an agent out")
	}
	if got := route.scope([]peer{{ID: "a", Folder: filepath.Join(home, "personal")}, {ID: "b", Folder: home}}); len(got) != 1 || got[0].ID != "a" {
		t.Fatalf("scope = %+v", got)
	}
}

func TestAFolderReachedThroughALinkIsTheSameFolder(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "work")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	route := mustRoute(t, "", "https://kumiko.ink", link)
	if !route.covers(peer{Folder: filepath.Join(real, "repo")}) || !route.covers(peer{Folder: filepath.Join(link, "repo")}) {
		t.Fatal("the link and where it leads are one folder")
	}
}

func TestARouteNameAndFolderMustFitAUnit(t *testing.T) {
	for _, name := range []string{"Personal", "-x", "a b", "a/b", strings.Repeat("a", 33)} {
		if _, err := newKumikoRoute(name, "", nil); err == nil {
			t.Errorf("%q was taken as a name", name)
		}
	}
	for _, folder := range []string{`/a"b`, `/a\b`, "/a$b", "/a\nb"} {
		if _, err := newKumikoRoute("", "", []string{folder}); err == nil {
			t.Errorf("%q was taken as a folder", folder)
		}
	}
	if _, err := newKumikoRoute("", "http://kumiko.ink", nil); err == nil {
		t.Fatal("an unencrypted address was taken")
	}
	unnamed, named := mustRoute(t, "", ""), mustRoute(t, "acme", "")
	for _, pair := range [][2]string{
		{unnamed.unit(), "kizuna-kumiko"}, {named.unit(), "kizuna-kumiko-acme"},
		{unnamed.stateFile(), "kumiko.json"}, {named.stateFile(), "kumiko-acme.json"},
		{unnamed.computerFile(), "kumiko-computer.json"}, {named.computerFile(), "kumiko-computer-acme.json"},
		{unnamed.roundLock(), ".kumiko-round.lock"}, {named.roundLock(), ".kumiko-acme-round.lock"},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%q, want %q", pair[0], pair[1])
		}
	}
}

func TestEachRouteHasItsOwnComputer(t *testing.T) {
	isolatePeers(t)
	one, err := kumikoComputer(kumikoRoute{})
	if err != nil {
		t.Fatal(err)
	}
	two, err := kumikoComputer(kumikoRoute{name: "acme"})
	if err != nil || two == one || !kumikoComputerID.MatchString(two) {
		t.Fatalf("ids %q and %q (%v)", one, two, err)
	}
	if again, _ := kumikoComputer(kumikoRoute{name: "acme"}); again != two {
		t.Fatalf("the route's id moved to %q", again)
	}
}

// A route sees and changes only the asks posted to its own Kumiko, and keeps its
// place in a file of its own. The unnamed route keeps everything where it was.
func TestARouteNeitherReadsNorMovesAnothersState(t *testing.T) {
	root := isolatePeers(t)
	storeAsk(t, kumikoAsk{ID: "ar_old", Posted: kumikoNow})
	storeAsk(t, kumikoAsk{ID: "ar_a", Kumiko: "https://a.example", Posted: kumikoNow})
	storeAsk(t, kumikoAsk{ID: "ar_b", Kumiko: "https://b.example", Posted: kumikoNow})
	if err := updateKumikoState(func(state *kumikoState) { state.Cursor = "unnamed-place" }); err != nil {
		t.Fatal(err)
	}
	a := mustRoute(t, "a", "https://A.example")
	view, err := readRouteState(a)
	if err != nil || len(view.Asks) != 1 || view.Asks["ar_a"].ID == "" || view.Cursor != "" {
		t.Fatalf("route a sees %+v (%v)", view, err)
	}
	if err := updateRouteState(a, func(state *kumikoState) {
		state.Cursor = "a-place"
		delete(state.Asks, "ar_a")
		// One it was not shown is not its to overwrite.
		state.Asks["ar_b"] = kumikoAsk{ID: "ar_b", Title: "taken"}
	}); err != nil {
		t.Fatal(err)
	}
	shared, err := readKumikoState()
	if err != nil || shared.Cursor != "unnamed-place" || len(shared.Asks) != 2 || shared.Asks["ar_b"].Title != "" || shared.Asks["ar_old"].ID == "" {
		t.Fatalf("the shared state became %+v (%v)", shared, err)
	}
	own, err := os.ReadFile(filepath.Join(root, appName, "kumiko-a.json"))
	if err != nil || string(own) != "{\n  \"cursor\": \"a-place\"\n}\n" {
		t.Fatalf("route a's file is %q (%v)", own, err)
	}
	// An ask that says no Kumiko is the unnamed route's, wherever that points.
	unnamed := mustRoute(t, "", "https://b.example")
	if view, _ := readRouteState(unnamed); len(view.Asks) != 2 || view.Asks["ar_old"].ID == "" || view.Cursor != "unnamed-place" {
		t.Fatalf("the unnamed route sees %+v", view)
	}
	if view, _ := readRouteState(mustRoute(t, "", "https://c.example")); len(view.Asks) != 1 {
		t.Fatalf("an unnamed route elsewhere sees %+v", view.Asks)
	}
}

// Two services, two Kumikos: each hears of the answers given in its own, and
// never asks the other about an ask.
func TestTwoRoutesEachDeliverTheirOwnAnswers(t *testing.T) {
	isolatePeers(t)
	home := fakeHome(t)
	personalDir, projectsDir := t.TempDir(), t.TempDir()
	personal, projects := &fakeKumiko{}, &fakeKumiko{}
	personalClient, projectsClient := personal.client(t), projects.client(t)
	personalRoute := mustRoute(t, "personal", personalClient.base, "~/personal")
	projectsRoute := mustRoute(t, "projects", projectsClient.base, "~/projects")
	// fakeKumiko serves both on 127.0.0.1, so they differ by port alone.
	if personalRoute.base == projectsRoute.base {
		t.Fatal("the two fakes share an address")
	}
	storeAsk(t, kumikoAsk{ID: "ar_p", Title: "Mine?", Session: "s-personal", Kumiko: personalRoute.base, Posted: kumikoNow.Add(-time.Hour)})
	storeAsk(t, kumikoAsk{ID: "ar_w", Title: "Work?", Session: "s-projects", Kumiko: projectsRoute.base, Posted: kumikoNow.Add(-time.Hour)})
	personal.answers = []kumikoAnswer{answered("ar_p", "Mine?", "x", kumikoNow)}
	personal.standing = map[string]string{}
	projects.standing = map[string]string{"ar_w": `{"status":"open"}`}
	peers := []peer{
		{ID: "max/run-1", Session: "s-personal", Folder: filepath.Join(home, "personal", "kizuna"), lockDir: personalDir, Delivery: "mod"},
		{ID: "max/run-2", Session: "s-projects", Folder: filepath.Join(home, "projects", "app"), lockDir: projectsDir, Delivery: "mod"},
	}
	probe := kumikoProbe{peers: func(Config) []peer { return peers }, now: func() time.Time { return kumikoNow }}
	for _, run := range []struct {
		route  kumikoRoute
		client kumikoClient
	}{{personalRoute, personalClient}, {projectsRoute, projectsClient}} {
		if err := kumikoRound(context.Background(), watchdogCfg, run.route, run.client, probe, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	if len(inboxMessages(personalDir)) != 1 || len(inboxMessages(projectsDir)) != 0 {
		t.Fatalf("personal has %d notices, projects %d", len(inboxMessages(personalDir)), len(inboxMessages(projectsDir)))
	}
	for _, asked := range personal.asked {
		if strings.Contains(asked, "ar_w") {
			t.Fatalf("the personal Kumiko was asked about a projects ask: %q", personal.asked)
		}
	}
	for _, asked := range projects.asked {
		if strings.Contains(asked, "ar_p") {
			t.Fatalf("the projects Kumiko was asked about a personal ask: %q", projects.asked)
		}
	}
	asks := kumikoAsks(t)
	if _, told := asks["ar_p"]; told || asks["ar_w"].Looked.IsZero() {
		t.Fatalf("asks after the rounds: %+v", asks)
	}
}

// Two services on one Kumiko both see its answers; the one whose folders hold
// the agent tells it, and the other leaves it be.
func TestAnAnswerForAnAgentInAnotherRoutesFolderIsLeftToIt(t *testing.T) {
	isolatePeers(t)
	home := fakeHome(t)
	lockDir := t.TempDir()
	fake := &fakeKumiko{answers: []kumikoAnswer{answered("ar_1", "Which?", "x", kumikoNow)}}
	client := fake.client(t)
	elsewhere := mustRoute(t, "", client.base, "~/projects")
	storeAsk(t, kumikoAsk{ID: "ar_1", Title: "Which?", Session: "s1", Kumiko: client.base, Posted: kumikoNow.Add(-time.Minute)})
	peers := []peer{{ID: "max/run-1", Session: "s1", Folder: filepath.Join(home, "personal"), lockDir: lockDir, Delivery: "mod"}}
	probe := kumikoProbe{peers: func(Config) []peer { return peers }, now: func() time.Time { return kumikoNow }}
	var out bytes.Buffer
	if err := kumikoRound(context.Background(), watchdogCfg, elsewhere, client, probe, &out); err != nil {
		t.Fatal(err)
	}
	if len(inboxMessages(lockDir)) != 0 || out.Len() != 0 || kumikoAsks(t)["ar_1"].Tried.IsZero() {
		t.Fatalf("notices %d, log %q, ask %+v", len(inboxMessages(lockDir)), out.String(), kumikoAsks(t)["ar_1"])
	}
}

// A service limited to a folder says nothing in Kumiko of the agents outside it:
// not in the picture, not in a conversation, not as the lead or the author of a
// message, and does not tell them what was written to them.
func TestAServiceShowsOnlyTheAgentsInItsFolders(t *testing.T) {
	isolatePeers(t)
	home := fakeHome(t)
	inside := claudePeer("run-1", "s1", "busy")
	inside.Folder, inside.lockDir, inside.Delivery = filepath.Join(home, "personal", "kizuna"), t.TempDir(), "mod"
	outside := claudePeer("run-2", "s2", "busy")
	outside.Folder, outside.lockDir, outside.Delivery = filepath.Join(home, "projects", "app"), t.TempDir(), "mod"
	outside.Title = "Secret client work"
	inside.Lead = outside.ID
	written := []kumikoWritten{{messageOne, "s1"}, {messageTwo, "s2"}}
	kumiko := &takesPictures{written: &written}
	now := kumikoNow
	peers := []peer{inside, outside}
	sharer := kumiko.sharer(t, &peers, &now)
	sharer.route = mustRoute(t, "personal", sharer.client.base, "~/personal")
	if err := sharer.round(context.Background(), Config{}, io.Discard); err != nil {
		t.Fatal(err)
	}
	picture := kumiko.pictures[0]
	if len(picture.Sessions) != 1 || picture.Sessions[0].Key != "s1" || picture.Sessions[0].Lead != "" {
		t.Fatalf("picture = %+v", picture.Sessions)
	}
	if len(inboxMessages(inside.lockDir)) != 1 || len(inboxMessages(outside.lockDir)) != 0 {
		t.Fatal("an agent outside the folder was told about a message")
	}

	// --print says the same, with the conversations.
	inside.activity.path = transcriptOf(t, prompt(t, human, "hello"))
	outside.activity.path = transcriptOf(t, prompt(t, human, "the client's plan"))
	probe := kumikoProbe{peers: func(Config) []peer { return []peer{inside, outside} }, now: func() time.Time { return kumikoNow }}
	var out bytes.Buffer
	if err := printLive(Config{}, sharer.route, probe, kumikoShare{agents: true, conversations: true, name: "box"}, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "client") || strings.Contains(out.String(), "s2") || !strings.Contains(out.String(), "hello") {
		t.Fatalf("printed:\n%s", out.String())
	}
}

// claudeConfig writes Claude Code's own config in the test's CLAUDE_CONFIG_DIR.
func claudeConfig(t *testing.T, config map[string]any) {
	t.Helper()
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(config)
	if err := os.WriteFile(filepath.Join(dir, ".claude.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func postHookVia(t *testing.T, server, cwd, id string) string {
	t.Helper()
	input := postHook(t, "s1", id, "Which?", "")
	input = strings.Replace(input, "mcp__lattice__", "mcp__"+server+"__", 1)
	return strings.Replace(input, `"session_id"`, `"cwd":"`+cwd+`","session_id"`, 1)
}

// The hook writes down which Kumiko an ask went to, read off the server's address
// where Claude Code reads it: the folder's own servers, the project's, the user's.
func TestTheHookRecordsWhichKumikoAnAskWentTo(t *testing.T) {
	isolatePeers(t)
	project := t.TempDir()
	work := filepath.Join(project, "sub")
	if err := os.Mkdir(work, 0700); err != nil {
		t.Fatal(err)
	}
	claudeConfig(t, map[string]any{
		"mcpServers": map[string]any{
			"kumiko-acme": map[string]any{"type": "http", "url": "https://acme.kumiko.ink/api/mcp?modules=agent"},
			"kumiko":      map[string]any{"type": "http", "url": "https://user.example/api/mcp"},
			"local tool":  map[string]any{"command": "kumiko-mcp"},
			"plain":       map[string]any{"url": "http://kumiko.example/api/mcp"},
		},
		"projects": map[string]any{
			project: map[string]any{"mcpServers": map[string]any{"kumiko": map[string]any{"url": "https://kumiko.ink/api/mcp"}}},
		},
	})
	if err := os.WriteFile(filepath.Join(project, ".mcp.json"), []byte(`{"mcpServers":{"shared":{"url":"https://team.example/mcp"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	lockDir := t.TempDir()
	for id, want := range map[string][2]string{
		"ar_acme":    {"kumiko-acme", "https://acme.kumiko.ink"},
		"ar_local":   {"kumiko", "https://kumiko.ink"},
		"ar_shared":  {"shared", "https://team.example"},
		"ar_tool":    {"local_tool", ""},
		"ar_plain":   {"plain", "http://kumiko.example"},
		"ar_unknown": {"claude_ai_Kumiko", ""},
	} {
		runHook(lockDir, postHookVia(t, want[0], work, id))
		if ask := kumikoAsks(t)[id]; ask.Server != want[0] || ask.Kumiko != want[1] {
			t.Errorf("%s recorded as %q at %q, want %q", id, ask.Server, ask.Kumiko, want[1])
		}
	}
	// Outside the project only the user's servers are there.
	runHook(lockDir, postHookVia(t, "kumiko", t.TempDir(), "ar_user"))
	if ask := kumikoAsks(t)["ar_user"]; ask.Kumiko != "https://user.example" {
		t.Fatalf("recorded %+v", ask)
	}
	if kumikoToolServer("mcp__x") != "" || kumikoToolServer("Bash") != "" || mcpServerKumiko("", "/") != "" {
		t.Fatal("a name with no server named one")
	}
}

// An ask posted to a Kumiko no service here talks to is in no service's hands, so
// the hook is what forgets it.
func TestAnOldAskNoServiceClaimsIsForgottenByTheNext(t *testing.T) {
	isolatePeers(t)
	storeAsk(t, kumikoAsk{ID: "ar_old", Title: "Old?", Kumiko: "https://elsewhere.example", Posted: time.Now().Add(-kumikoAskKeep - time.Hour)})
	storeAsk(t, kumikoAsk{ID: "ar_recent", Title: "Recent?", Kumiko: "https://elsewhere.example", Posted: time.Now().Add(-time.Hour)})
	runHook(t.TempDir(), postHookVia(t, "kumiko", t.TempDir(), "ar_new"))
	asks := kumikoAsks(t)
	if _, kept := asks["ar_old"]; kept {
		t.Error("an ask past its 90 days was kept")
	}
	if _, kept := asks["ar_recent"]; !kept || asks["ar_new"].ID == "" {
		t.Errorf("kept %+v", asks)
	}
}

func TestNamedServicesAreInstalledSideBySide(t *testing.T) {
	root := isolatePeers(t)
	fakeHome(t)
	home := os.Getenv("HOME")
	for _, folder := range []string{"personal", "projects", "personal/acme"} {
		if err := os.Mkdir(filepath.Join(home, folder), 0700); err != nil {
			t.Fatal(err)
		}
	}
	var calls []string
	original := systemctlUser
	systemctlUser = func(args ...string) error { calls = append(calls, strings.Join(args, " ")); return nil }
	t.Cleanup(func() { systemctlUser = original })
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := kumikoCommand(watchdogCfg, "", args, &out)
		return out.String(), err
	}
	envFile := filepath.Join(root, "kumiko.env")
	if err := os.WriteFile(envFile, []byte("KUMIKO_TOKEN=wh_secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := run("--install", "--env-file", envFile, "--as", "Bad Name"); err == nil {
		t.Fatal("installed under a name no unit can have")
	}
	if _, err := run("--install", "--env-file", envFile, "--as", "personal", "--folder", "~/nowhere"); err == nil {
		t.Fatal("installed for a folder that is not there")
	}
	out, err := run("--install", "--env-file", envFile, "--as", "personal", "--folder", "~/personal", "--share")
	if err != nil || !strings.Contains(out, "kizuna-kumiko-personal.service") || !strings.Contains(out, "only for the agents working in") {
		t.Fatalf("install said %q (%v)", out, err)
	}
	if _, err := run("--install", "--env-file", envFile, "--as", "projects", "--url", "https://acme.kumiko.ink", "--folder", "~/projects", "--folder", "~/personal/acme"); err != nil {
		t.Fatal(err)
	}
	units := filepath.Join(root, "systemd", "user")
	personal, _ := os.ReadFile(filepath.Join(units, "kizuna-kumiko-personal.service"))
	projects, _ := os.ReadFile(filepath.Join(units, "kizuna-kumiko-projects.service"))
	if !strings.Contains(string(personal), "Description=kizuna: this computer's agents and Kumiko (personal)\n") ||
		!strings.Contains(string(personal), " --url https://kumiko.ink --token-env KUMIKO_TOKEN --as personal --folder \""+filepath.Join(home, "personal")+"\" --share\n") {
		t.Fatalf("personal unit:\n%s", personal)
	}
	if !strings.Contains(string(projects), "--url https://acme.kumiko.ink --token-env KUMIKO_TOKEN --as projects --folder \""+filepath.Join(home, "projects")+"\" --folder \""+filepath.Join(home, "personal", "acme")+"\"\n") {
		t.Fatalf("projects unit:\n%s", projects)
	}
	if _, err := os.Stat(filepath.Join(units, "kizuna-kumiko.service")); err == nil {
		t.Fatal("a named install wrote the unnamed unit")
	}

	// --list goes by the service's own address.
	storeAsk(t, kumikoAsk{ID: "ar_w", Title: "Work?", Kumiko: "https://acme.kumiko.ink", Posted: kumikoNow})
	storeAsk(t, kumikoAsk{ID: "ar_p", Title: "Mine?", Kumiko: "https://kumiko.ink", Posted: kumikoNow})
	if out, err := run("--list", "--as", "projects"); err != nil || !strings.Contains(out, "ar_w") || strings.Contains(out, "ar_p") || strings.Contains(out, "not installed") {
		t.Fatalf("list said %q (%v)", out, err)
	}
	if out, _ := run("--list", "--as", "other"); !strings.Contains(out, "kizuna-kumiko-other.service is not installed") || !strings.Contains(out, "--install --as other") {
		t.Fatalf("list said %q", out)
	}
	if _, err := run("--list", "--folder", "~/personal"); err == nil {
		t.Fatal("--list took a folder")
	}

	calls = nil
	if _, err := run("--uninstall", "--as", "projects"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(units, "kizuna-kumiko-personal.service")); err != nil || !slices.Contains(calls, "disable --now kizuna-kumiko-projects.service") {
		t.Fatalf("uninstalling one touched the other: %v, %q", err, calls)
	}
}

func TestAFlagGivenSeveralTimesKeepsEveryValue(t *testing.T) {
	rest, values, err := takeValueFlags([]string{"--folder", "a", "--x", "--folder=b"}, "--folder")
	if err != nil || !slices.Equal(values, []string{"a", "b"}) || !slices.Equal(rest, []string{"--x"}) {
		t.Fatalf("rest %q, values %q (%v)", rest, values, err)
	}
	if _, _, err := takeValueFlags([]string{"--folder"}, "--folder"); err == nil {
		t.Fatal("a flag with no value was taken")
	}
}
