package main

import (
	"bytes"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func presetNames(presets []Preset) []string {
	names := make([]string, len(presets))
	for index, preset := range presets {
		names[index] = preset.Name
	}
	return names
}

func TestProfilePresetsMergeProviderAndProfile(t *testing.T) {
	provider := map[string][]Preset{
		"claude": {
			{Name: "haiku", Args: []string{"--model", "haiku"}},
			{Name: "fable", Args: []string{"--model", "fable"}},
			{Name: "opus", Args: []string{"--model", "opus"}},
		},
		"codex": {{Name: "fast", Args: []string{"-m", "mini"}}},
	}
	profile := Profile{Name: "ultra", Provider: "claude", Presets: []Preset{
		{Name: "review", Args: []string{"--permission-mode", "plan"}},
		{Name: "fable", Args: []string{"--model", "fable-5-2"}},
		{Name: "opus", Hide: true},
	}}
	got := profilePresets(provider, profile)
	if names := presetNames(got); !slices.Equal(names, []string{"haiku", "fable", "review"}) {
		t.Fatalf("presets = %v, want the provider's in order, fable replaced in place, opus hidden, review after", names)
	}
	if !slices.Equal(got[1].Args, []string{"--model", "fable-5-2"}) {
		t.Fatalf("fable = %v, want the profile's own", got[1].Args)
	}
	if other := profilePresets(provider, Profile{Name: "w", Provider: "codex"}); !slices.Equal(presetNames(other), []string{"fast"}) {
		t.Fatalf("codex presets = %v, want only codex's", presetNames(other))
	}
	if none := profilePresets(nil, Profile{Name: "x", Provider: "opencode"}); len(none) != 0 {
		t.Fatalf("a profile with none has %v", none)
	}
}

func TestWithPresetPlacesArgsAndReplacesEnv(t *testing.T) {
	profile := Profile{Name: "ultra", Provider: "claude", Command: "claude",
		DefaultArgs: []string{"--permission-mode", "auto"}, DefaultEnv: []string{"FOO=1", "BAR=2"}}
	view := withPreset(profile, Preset{Name: "haiku", Env: []string{"FOO=9"}, Args: []string{"--model", "haiku"}})
	if !slices.Equal(view.DefaultArgs, []string{"--permission-mode", "auto", "--model", "haiku"}) {
		t.Fatalf("args = %v", view.DefaultArgs)
	}
	if !slices.Equal(view.DefaultEnv, []string{"BAR=2", "FOO=9"}) {
		t.Fatalf("env = %v, want the preset's FOO over the default's", view.DefaultEnv)
	}
	if model, source := launchModel(view); model != "haiku" || source != "from args" {
		t.Fatalf("model = %q %q, want the preset's", model, source)
	}
	if !slices.Equal(profile.DefaultArgs, []string{"--permission-mode", "auto"}) {
		t.Fatalf("the stored defaults changed: %v", profile.DefaultArgs)
	}
}

func TestSplitLaunchWordsAndNames(t *testing.T) {
	env, args := splitLaunchWords([]string{"FOO=1", "BAR=a b", "--model", "haiku", "X=1"})
	if !slices.Equal(env, []string{"FOO=1", "BAR=a b"}) || !slices.Equal(args, []string{"--model", "haiku", "X=1"}) {
		t.Fatalf("env %v args %v", env, args)
	}
	for _, bad := range []string{"", "a b", "[x]", "-x", "a=b"} {
		if validPresetName(bad) == nil {
			t.Errorf("name %q was accepted", bad)
		}
	}
	if err := validPresetName("haiku-4.5"); err != nil {
		t.Fatal(err)
	}
}

func TestPresetCommandRoundTrip(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "profiles.json")
	cfg := Config{Profiles: []Profile{{Name: "ultra", Provider: "claude", Command: "claude"}, {Name: "max", Provider: "claude", Command: "claude"}}}
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := presetCommand(args, &cfg, path, &out)
		return out.String(), err
	}
	if _, err := run("add", "--provider", "claude", "haiku", "--model", "haiku"); err != nil {
		t.Fatal(err)
	}
	if _, err := run("add", "--provider", "claude", "fable", "--model", "fable"); err != nil {
		t.Fatal(err)
	}
	if _, err := run("add", "--profile", "ultra", "quiet", "DISABLE_X=1", "--verbose"); err != nil {
		t.Fatal(err)
	}
	if out, err := run("hide", "max", "fable"); err != nil || !strings.Contains(out, "hid preset fable from max") {
		t.Fatalf("hide: %q %v", out, err)
	}
	saved, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	ultra, _ := findProfile(saved, "ultra")
	if names := presetNames(profilePresets(saved.ProviderPresets, ultra)); !slices.Equal(names, []string{"haiku", "fable", "quiet"}) {
		t.Fatalf("ultra = %v", names)
	}
	if quiet, _ := findPreset(saved, ultra, "quiet"); !slices.Equal(quiet.Env, []string{"DISABLE_X=1"}) || !slices.Equal(quiet.Args, []string{"--verbose"}) {
		t.Fatalf("quiet = %+v", quiet)
	}
	maxProfile, _ := findProfile(saved, "max")
	if names := presetNames(profilePresets(saved.ProviderPresets, maxProfile)); !slices.Equal(names, []string{"haiku"}) {
		t.Fatalf("max = %v, want fable hidden", names)
	}
	out, err := run("list")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"claude (every profile)  [haiku]  --model haiku", "max  [fable]  hidden", "ultra  [quiet]  DISABLE_X=1 --verbose"} {
		if !strings.Contains(out, want) {
			t.Fatalf("list is missing %q:\n%s", want, out)
		}
	}
	if out, _ := run("list", "max"); out != "max [haiku]  --model haiku\n" {
		t.Fatalf("list max = %q", out)
	}
	// Adding a name again replaces it where it stands.
	if _, err := run("add", "--provider", "claude", "haiku", "--model", "haiku-5-5"); err != nil {
		t.Fatal(err)
	}
	if got := cfg.ProviderPresets["claude"]; got[0].Name != "haiku" || got[0].Args[1] != "haiku-5-5" {
		t.Fatalf("replace moved or missed it: %+v", got)
	}
	if _, err := run("rm", "--profile", "max", "fable"); err != nil {
		t.Fatal(err)
	}
	if _, err := run("rm", "--provider", "claude", "haiku"); err != nil {
		t.Fatal(err)
	}
	if _, err := run("rm", "--provider", "claude", "fable"); err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.ProviderPresets["claude"]; ok {
		t.Fatal("an emptied provider list was left behind")
	}
	if out, _ := run("list", "max"); out != "max has no presets\n" {
		t.Fatalf("list max = %q", out)
	}
}

func TestPresetCommandRefusals(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "profiles.json")
	cfg := Config{Profiles: []Profile{{Name: "ultra", Provider: "claude", Command: "claude"}}}
	for _, args := range [][]string{
		{},
		{"nope"},
		{"add", "--provider", "gemini", "x", "--y"},
		{"add", "--profile", "ghost", "x", "--y"},
		{"add", "--provider", "claude", "x"},
		{"add", "--provider", "claude", "bad name", "--y"},
		{"add", "--provider", "claude", "iso", "CLAUDE_CONFIG_DIR=/tmp", "--y"},
		{"add", "--profile", "ultra", "iso", "KIZUNA_PROFILE=x"},
		{"rm", "--provider", "claude", "missing"},
		{"hide", "ultra", "missing"},
		{"hide", "ultra"},
		{"list", "a", "b"},
	} {
		if err := presetCommand(args, &cfg, path, &bytes.Buffer{}); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
	if _, err := findPreset(cfg, cfg.Profiles[0], "x"); err == nil || !strings.Contains(err.Error(), "has no presets") {
		t.Fatalf("findPreset on none: %v", err)
	}
	cfg.ProviderPresets = map[string][]Preset{"claude": {{Name: "haiku", Args: []string{"--model", "haiku"}}}}
	if _, err := findPreset(cfg, cfg.Profiles[0], "x"); err == nil || !strings.Contains(err.Error(), "it has haiku") {
		t.Fatalf("findPreset names what there is: %v", err)
	}
}

func TestParseLaunchFlags(t *testing.T) {
	for _, tc := range []struct {
		in     []string
		plain  bool
		preset string
		rest   []string
	}{
		{[]string{"ultra", "-p", "x"}, false, "", []string{"ultra", "-p", "x"}},
		{[]string{"-p", "ultra"}, true, "", []string{"ultra"}},
		{[]string{"--preset", "haiku", "ultra", "--preset", "z"}, false, "haiku", []string{"ultra", "--preset", "z"}},
		{[]string{"--preset=haiku", "--plain", "ultra"}, true, "haiku", []string{"ultra"}},
	} {
		flags, rest, err := parseLaunchFlags(tc.in)
		if err != nil || flags.plain != tc.plain || flags.preset != tc.preset || !slices.Equal(rest, tc.rest) {
			t.Errorf("%v = %+v %v %v", tc.in, flags, rest, err)
		}
	}
	if _, _, err := parseLaunchFlags([]string{"--preset"}); err == nil {
		t.Fatal("a bare --preset was accepted")
	}
}

func TestLaunchFlaggedRefusesUnknownPresetAndResume(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg := Config{
		Profiles:        []Profile{{Name: "ultra", Provider: "claude", Command: "claude"}},
		ProviderPresets: map[string][]Preset{"claude": {{Name: "haiku", Args: []string{"--model", "haiku"}}}},
	}
	if err := launchFlagged(cfg, cfg.Profiles[0], launchFlags{preset: "nope"}, nil, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("an unknown preset launched")
	}
	err := launchFlagged(cfg, cfg.Profiles[0], launchFlags{preset: "haiku"}, []string{"resume"}, &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "new session") {
		t.Fatalf("resume with a preset: %v", err)
	}
}

func presetModel() tuiModel {
	m := wideModel([]Profile{
		{Name: "ultra", Provider: "claude", Command: "claude"},
		{Name: "codex-work", Provider: "codex", Command: "codex"},
	})
	m.providerPresets = map[string][]Preset{"claude": {
		{Name: "haiku", Args: []string{"--model", "haiku"}},
		{Name: "fable", Args: []string{"--model", "fable"}},
	}}
	m.followSelection("ultra")
	return m
}

func pressList(t *testing.T, m tuiModel, key tea.KeyMsg) tuiModel {
	t.Helper()
	updated, _ := m.updateList(key)
	return updated.(tuiModel)
}

func TestBoardCyclesPresetsWithArrows(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := presetModel()
	right, left := tea.KeyMsg{Type: tea.KeyRight}, tea.KeyMsg{Type: tea.KeyLeft}
	profile, _ := m.selectedProfile()
	var seen []string
	for range 4 {
		m = pressList(t, m, right)
		preset, _ := m.selectedPreset(profile)
		seen = append(seen, preset.Name)
	}
	if !slices.Equal(seen, []string{"haiku", "fable", "", "haiku"}) {
		t.Fatalf("right cycles %v, want haiku, fable, plain, haiku", seen)
	}
	m = pressList(t, m, left)
	m = pressList(t, m, left)
	if preset, _ := m.selectedPreset(profile); preset.Name != "fable" {
		t.Fatalf("left twice from haiku lands on %q, want fable through plain", preset.Name)
	}
	view := m.View()
	for _, want := range []string{"▌ ultra [fable]", "claude --model fable", "←→ preset"} {
		if !strings.Contains(view, want) {
			t.Fatalf("view is missing %q:\n%s", want, view)
		}
	}
	// Moving off the row drops the preset: it was for this launch of this row.
	m = pressList(t, m, tea.KeyMsg{Type: tea.KeyDown})
	m = pressList(t, m, tea.KeyMsg{Type: tea.KeyUp})
	if _, ok := m.selectedPreset(profile); ok {
		t.Fatal("the preset survived the cursor leaving")
	}
	if strings.Contains(m.View(), "[fable]") {
		t.Fatal("the tag is still drawn")
	}
}

func TestBoardPresetsOnlyWhereOffered(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := presetModel()
	m.followSelection("codex-work")
	m = pressList(t, m, tea.KeyMsg{Type: tea.KeyRight})
	if !strings.Contains(m.status, "codex-work has no presets") {
		t.Fatalf("status = %q", m.status)
	}
	if strings.Contains(m.View(), "←→ preset") {
		t.Fatal("the bar offers presets on a row that has none")
	}
}

func TestPromptOpensWithTheChosenPreset(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := presetModel()
	m = pressList(t, m, tea.KeyMsg{Type: tea.KeyRight})
	m = pressList(t, m, keyRunes("p"))
	if m.mode != tuiParams || m.params != "--model haiku" {
		t.Fatalf("mode %v params %q, want the prompt holding the preset", m.mode, m.params)
	}
	if m.chosen != (chosenPreset{}) {
		t.Fatal("the preset is still chosen after handing it to the prompt")
	}
}

func TestNameCellGivesWayToTheName(t *testing.T) {
	m := presetModel()
	m = pressList(t, m, tea.KeyMsg{Type: tea.KeyRight})
	profile, _ := m.selectedProfile()
	ink := selectedPen(true)
	if cell := m.nameCell(ink, nameActiveStyle, profile, true, boardColumns{name: 10}); !strings.Contains(cell, "ultra [h") {
		t.Fatalf("narrow cell = %q, want the tag cut before the name", cell)
	}
	if cell := m.nameCell(ink, nameActiveStyle, profile, false, boardColumns{name: 22}); strings.Contains(cell, "[") {
		t.Fatalf("an unselected row carries the tag: %q", cell)
	}
}
