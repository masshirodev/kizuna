package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeHome is a home folder named after a person, under the test's own
// directory, and set as HOME.
func fakeHome(t *testing.T) string {
	t.Helper()
	home := filepath.Join(t.TempDir(), "ana.lima")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	return home
}

func TestTheHomeFolderAndTheLoginNameAreRewritten(t *testing.T) {
	home := fakeHome(t)
	r := redactorFor(home, "ana.lima")
	for in, want := range map[string]string{
		"edited " + home + "/personal/kizuna/main.go": "edited ~/personal/kizuna/main.go",
		"cd " + home:                   "cd ~",
		"(" + home + ")":               "(~)",
		home + "/a and " + home + "/b": "~/a and ~/b",
		claudeProjectKey(home) + "-personal-kizuna/x.jsonl": "~-personal-kizuna/x.jsonl",
		"Ana wrote to ana.lima@example.com":                 "[user] wrote to [user]@example.com",
		"ana ana":                                           "[user] [user]",
		"ana_lima_notes":                                    "[user]_[user]_notes",
		"LIMA said":                                         "[user] said",
		"banana and analima stay":                           "banana and analima stay",
		"nothing here":                                      "nothing here",
	} {
		if got := r.text(in); got != want {
			t.Errorf("%q became %q, want %q", in, got, want)
		}
	}
	// Only the whole folder is the home: a neighbour whose name starts the same
	// is not inside it.
	if got := r.text(home + "x/file"); strings.Contains(got, "~") {
		t.Errorf("a neighbour of the home became %q", got)
	}
}

func TestALoginThatNamesNobodyIsLeftInTheProse(t *testing.T) {
	home := fakeHome(t)
	if got := redactorFor(home, "root").text("the root cause, in " + home); got != "the root cause, in ~" {
		t.Fatalf("got %q", got)
	}
	// Two letters are in too many words; the longer part still goes.
	if got := redactorFor(home, "jo.silva").text("jo told Silva"); got != "jo told [user]" {
		t.Fatalf("got %q", got)
	}
	if got := redactorFor("", "").text("/ stays /"); got != "/ stays /" {
		t.Fatalf("got %q", got)
	}
}

func TestAHomeInsideALinkOrAtTheEndOfASentenceIsRewritten(t *testing.T) {
	home := "/home/ana.lima"
	r := redactorFor(home, "ana.lima")
	for in, want := range map[string]string{
		"https://x.dev/open?file=%2Fhome%2Fana.lima%2Fprojects%2Fa.go": "https://x.dev/open?file=~%2Fprojects%2Fa.go",
		"vscode://file%2fhome%2fana.lima%2fa":                          "vscode://file~%2fa",
		"https://x.dev/%2Fmnt%2Fana%2Fa":                               "https://x.dev/%2Fmnt%2F[user]%2Fa",
		"file:///home/ana.lima/a.go":                                   "file://~/a.go",
		"100%25 banana":                                                "100%25 banana",
	} {
		if got := r.text(in); got != want {
			t.Errorf("%q became %q, want %q", in, got, want)
		}
	}
	// With a login that names nobody, only the folder can say who it is.
	for in, want := range map[string]string{
		"it is in /home/ana.lima. Then":  "it is in ~. Then",
		"it is in /home/ana.lima.":       "it is in ~.",
		"/home/ana.lima.old is not hers": "/home/ana.lima.old is not hers",
	} {
		if got := redactorFor(home, "root").text(in); got != want {
			t.Errorf("%q became %q, want %q", in, got, want)
		}
	}
}

func TestAHomeReachedThroughALinkIsRewrittenBothWays(t *testing.T) {
	real := fakeHome(t)
	link := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	r := redactorFor(link, "")
	if got := r.text(link + "/a " + real + "/b"); got != "~/a ~/b" {
		t.Fatalf("got %q", got)
	}
}

func TestEveryStringOfADocumentIsRewrittenAndNumbersKept(t *testing.T) {
	home := fakeHome(t)
	out, err := redactorFor(home, "ana.lima").json([]byte(`{"to":9007199254740993,"list":["` + home + `/x",true,null,{"` + home + `":"ana"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `{"list":["~/x",true,null,{"~":"[user]"}],"to":9007199254740993}` {
		t.Fatalf("got %s", out)
	}
	if _, err := redactorFor(home, "").json([]byte(`{`)); err == nil {
		t.Fatal("a broken document was taken")
	}
}

// What leaves for Kumiko, and what --print writes, says ~ and never the home:
// the picture, the conversations, and a field nobody told the rewrite about.
func TestNothingSentOrPrintedHoldsTheHomeFolder(t *testing.T) {
	isolatePeers(t)
	home := fakeHome(t)
	p := claudePeer("run-1", "s1", "idle")
	p.Title = "Fix " + home + "/personal/kizuna"
	p.activity.lastLine = "wrote " + claudeProjectKey(home) + "-personal/notes.md"
	p.activity.path = transcriptOf(t, prompt(t, human, "look at "+home+"/projects/x"))

	kumiko := &keepsTalk{at: map[string]int64{"s1": 0}}
	sharer := kumiko.sharer(t, []peer{p})
	if err := sharer.round(context.Background(), Config{}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(kumiko.batches) != 1 || kumiko.batches[0].Entries[0].Text != "look at ~/projects/x" {
		t.Fatalf("sent %+v", kumiko.batches)
	}

	var printed bytes.Buffer
	probe := kumikoProbe{peers: func(Config) []peer { return []peer{p} }, now: func() time.Time { return kumikoNow }}
	if err := printLive(Config{}, kumikoRoute{}, probe, kumikoShare{agents: true, conversations: true, name: "box"}, &printed); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(printed.String(), home) || !strings.Contains(printed.String(), "Fix ~/personal/kizuna") ||
		!strings.Contains(printed.String(), "wrote ~-personal/notes.md") || !strings.Contains(printed.String(), "look at ~/projects/x") {
		t.Fatalf("printed:\n%s", printed.String())
	}
	var whole map[string]any
	if err := json.Unmarshal(printed.Bytes(), &whole); err != nil {
		t.Fatalf("printed no JSON: %v", err)
	}
}

func TestThePictureLeavesRewritten(t *testing.T) {
	isolatePeers(t)
	home := fakeHome(t)
	kumiko := &takesPictures{}
	now := kumikoNow
	p := claudePeer("run-1", "s1", "busy")
	p.Goal = "keep " + home + " out"
	peers := []peer{p}
	sharer := kumiko.sharer(t, &peers, &now)
	if err := sharer.round(context.Background(), Config{}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(kumiko.pictures) != 1 || kumiko.pictures[0].Sessions[0].Goal != "keep ~ out" {
		t.Fatalf("sent %+v", kumiko.pictures)
	}
}
