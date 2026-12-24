package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

func testProfiles() []Profile {
	return []Profile{
		{Name: "claude-personal", Provider: "claude", Command: "claude"},
		{Name: "codex-work", Provider: "codex", Command: "codex"},
	}
}

// wideModel is a cockpit with room for all three columns, which is what most
// view assertions are about. Tests that care about a specific terminal size set
// width and height themselves.
func wideModel(profiles []Profile) tuiModel {
	return tuiModel{profiles: profiles, width: 140, height: 32}
}

func TestViewListsProfilesWithHelp(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	profiles := testProfiles()
	profiles[1].DefaultArgs = []string{"--search"}
	profiles[1].Notes = "work subscription"
	m := wideModel(profiles)
	m.usage = map[string]usageRemaining{"codex-work": {
		FiveHour: usageWindow{Percent: 56, Known: true},
		Weekly:   usageWindow{Percent: 73, Known: true},
	}}
	m.followSelection("codex-work")
	view := m.View()
	for _, want := range []string{"ACCOUNT", "claude-personal", "codex-work", "5-HOUR LEFT", "7-DAY LEFT", "56%", "73%",
		"codex --search", "work subscription", "↵ run", "R resume", "H hand off", "space all actions", "? keys"} {
		if !strings.Contains(view, want) {
			t.Fatalf("view is missing %q:\n%s", want, view)
		}
	}
	if !strings.Contains(view, "▌ codex-work") {
		t.Fatalf("selected profile is not marked:\n%s", view)
	}
}

func TestViewShowsAuthenticationColumn(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	credentials := filepath.Join(root, appName, "profiles", "claude-personal", "claude", ".credentials.json")
	if err := os.MkdirAll(filepath.Dir(credentials), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credentials, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(deepSeekKeyEnv, "sk-test")
	profiles := append(testProfiles(), Profile{Name: "deepseek", Provider: "deepseek", Command: "opencode"})
	view := wideModel(profiles).View()
	if !strings.Contains(view, "AUTH") {
		t.Fatalf("missing AUTH column header:\n%s", view)
	}
	if strings.Count(view, "● ok") != 1 || strings.Count(view, "○ login") != 1 || strings.Count(view, "● key") != 1 {
		t.Fatalf("auth column does not distinguish the three auth sources:\n%s", view)
	}
	if strings.Contains(view, "sk-test") {
		t.Fatalf("the API key value leaked into the view:\n%s", view)
	}
}

func TestViewShowsSelectedModelWhenKnown(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	writeProfileFile(t, root, `{"model":"opus"}`, "claude-personal", "claude", "settings.json")
	m := wideModel(testProfiles())
	if view := m.View(); !strings.Contains(view, "MODEL opus") {
		t.Fatalf("selected profile does not name its model:\n%s", view)
	}
	// A profile with no discoverable model says the CLI picks, rather than
	// naming a model it cannot vouch for.
	m.cursor = 1
	if view := m.View(); !strings.Contains(view, "MODEL default") || strings.Contains(view, "MODEL opus") {
		t.Fatalf("a profile with no discoverable model named one:\n%s", view)
	}
}

// The selected-profile panel owns launch details, so a narrow table can keep
// both model and remaining usage visible without wrapping rows.
func TestViewKeepsModelAndUsageWhenNarrow(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	writeProfileFile(t, root, `{"model":"opus"}`, "claude-personal", "claude", "settings.json")
	usage := map[string]usageRemaining{"claude-personal": {
		FiveHour: usageWindow{Percent: 56, Known: true},
		Weekly:   usageWindow{Percent: 97, Known: true},
	}}
	narrow := tuiModel{profiles: testProfiles(), width: 46, height: 24, usage: usage}.View()
	if !strings.Contains(narrow, "5H") || !strings.Contains(narrow, "7D") || !strings.Contains(narrow, "56%") || !strings.Contains(narrow, "97%") {
		t.Fatalf("narrow view dropped the quota figures:\n%s", narrow)
	}
	for _, line := range strings.Split(narrow, "\n") {
		if lipgloss.Width(line) != 46 {
			t.Fatalf("line is %d columns wide, want 46:\n%q", lipgloss.Width(line), line)
		}
	}
}

func TestViewMarksRunningProfiles(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	profiles := testProfiles()
	dir := filepath.Join(root, appName, "profiles", profiles[1].Name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".active.lock"), []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	m := wideModel(profiles)
	m.cursor = 1
	loaded, _ := m.Update(m.loadCockpitCmd()().(cockpitLoadedMsg))
	view := loaded.(tuiModel).View()
	if !strings.Contains(view, "▶ 1") {
		t.Fatalf("the locked profile is not marked as running:\n%s", view)
	}
	if !strings.Contains(view, "RUNNING HERE") || strings.Contains(view, "nothing running") {
		t.Fatalf("the expanded row does not account for the running instance:\n%s", view)
	}
}

func TestViewCountsConcurrentProfileInstances(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	profile := Profile{Name: "codex-work", Provider: "codex", Command: "codex"}
	workdir := filepath.Join(root, appName, "profiles", profile.Name)
	for _, name := range []string{"run-one", "run-two"} {
		dir := filepath.Join(workdir, instancesDirectory, name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".active.lock"), []byte("1\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	m := wideModel([]Profile{profile})
	loaded, _ := m.Update(m.loadCockpitCmd()().(cockpitLoadedMsg))
	view := loaded.(tuiModel).View()
	if !strings.Contains(view, "▶ 2") {
		t.Fatalf("concurrent instance count missing:\n%s", view)
	}
	if strings.Count(view, "▶ ") < 3 {
		t.Fatalf("the expanded row does not list both instances:\n%s", view)
	}
}

// runningProfileFixture configures one profile and marks it running (a lock
// naming PID 1, which is always alive).
func runningProfileFixture(t *testing.T) (tuiModel, Profile) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	profile := Profile{Name: "claude-personal", Provider: "claude", Command: "claude", Notes: "old note"}
	path, err := configPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := saveConfig(path, Config{Profiles: []Profile{profile}}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, appName, "profiles", profile.Name, instancesDirectory, "run-one")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".active.lock"), []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return tuiModel{profiles: []Profile{profile}, mode: tuiList, configPath: path, width: 100}, profile
}

func keyRunes(text string) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(text)}
}

// Default args and the note are read only at launch, so a running profile's
// can change; its name, provider and command cannot.
func TestEditingARunningProfileLocksOnlyNameProviderAndCommand(t *testing.T) {
	m, profile := runningProfileFixture(t)
	updated, _ := m.updateList(keyRunes("e"))
	m = updated.(tuiModel)
	if m.mode != tuiForm {
		t.Fatalf("running profile did not open the editor: mode=%v status=%q", m.mode, m.status)
	}
	if m.form.field != 3 {
		t.Fatalf("editor opened on field %d, want default args (3)", m.form.field)
	}
	if view := strings.Join(m.formContent(100), "\n"); !strings.Contains(view, "locked until it stops") {
		t.Fatalf("editor does not say why fields are locked:\n%s", view)
	}
	// Tab only ever lands on the two editable fields.
	seen := map[int]bool{}
	for range 6 {
		updated, _ = m.updateForm(tea.KeyMsg{Type: tea.KeyTab})
		m = updated.(tuiModel)
		seen[m.form.field] = true
	}
	if len(seen) != 2 || !seen[3] || !seen[4] {
		t.Fatalf("tab visited fields %v, want only 3 and 4", seen)
	}
	// Typing on the note is saved.
	for m.form.field != 4 {
		updated, _ = m.updateForm(tea.KeyMsg{Type: tea.KeyTab})
		m = updated.(tuiModel)
	}
	updated, _ = m.updateForm(keyRunes("!"))
	m = updated.(tuiModel)
	updated, _ = m.updateForm(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(tuiModel)
	if m.mode != tuiList {
		t.Fatalf("save refused: %q", m.status)
	}
	cfg, err := loadConfig(m.configPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Profiles[0]; got.Notes != "old note!" || got.Name != profile.Name || got.Command != profile.Command {
		t.Fatalf("saved profile = %+v", got)
	}
}

// The lock holds at save as well, for a form opened before the profile started.
func TestSaveRefusesRenamingAProfileThatIsRunning(t *testing.T) {
	m, profile := runningProfileFixture(t)
	m.mode = tuiForm
	m.form = profileForm{name: "renamed", provider: profile.Provider, command: profile.Command,
		notes: profile.Notes, original: profile.Name}
	if err := m.saveForm(); err == nil || !strings.Contains(err.Error(), "stop claude-personal before changing") {
		t.Fatalf("save of a renamed running profile = %v, want refused", err)
	}
}

func TestKillPickerListsEachRunningInstance(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	profile := Profile{Name: "codex-work", Provider: "codex", Command: "codex"}
	workdir := filepath.Join(root, appName, "profiles", profile.Name)
	for _, name := range []string{"run-one", "run-two"} {
		dir := filepath.Join(workdir, instancesDirectory, name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".active.lock"), []byte("1\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	m := tuiModel{profiles: []Profile{profile}, width: 80}
	updated, _ := m.updateList(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("K")})
	got := updated.(tuiModel)
	if got.mode != tuiConfirmKill || len(got.instances) != 2 {
		t.Fatalf("kill picker = mode %v with %d instances", got.mode, len(got.instances))
	}
	view := got.View()
	for _, want := range []string{"Instance 1 (PID 1)", "Instance 2 (PID 1)", "stops them"} {
		if !strings.Contains(view, want) {
			t.Fatalf("kill picker is missing %q:\n%s", want, view)
		}
	}
}

func TestTerminateProfileLockStopsOnlySelectedInstance(t *testing.T) {
	first := exec.Command("sleep", "30")
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	second := exec.Command("sleep", "30")
	if err := second.Start(); err != nil {
		_ = first.Process.Kill()
		_ = first.Wait()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = first.Process.Kill()
		_ = first.Wait()
		_ = second.Process.Kill()
		_ = second.Wait()
	})

	dir := t.TempDir()
	firstDir := filepath.Join(dir, instancesDirectory, "run-one")
	secondDir := filepath.Join(dir, instancesDirectory, "run-two")
	for lockDir, command := range map[string]*exec.Cmd{firstDir: first, secondDir: second} {
		if err := os.MkdirAll(lockDir, 0700); err != nil {
			t.Fatal(err)
		}
		lock := fmt.Sprintf("%d\n%d\n", os.Getpid(), command.Process.Pid)
		if err := os.WriteFile(filepath.Join(lockDir, ".active.lock"), []byte(lock), 0600); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := terminateProfileLock(firstDir); err != nil {
		t.Fatal(err)
	}
	if err := first.Wait(); err == nil {
		t.Fatal("selected instance did not stop")
	}
	if err := second.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("unselected instance was stopped: %v", err)
	}
}

func TestChangeFolderUsesRelativeDirectory(t *testing.T) {
	root := t.TempDir()
	folder := filepath.Join(root, "project")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	m := tuiModel{profiles: testProfiles(), workingDir: root}
	updated, _ := m.updateList(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("c")})
	got := updated.(tuiModel)
	if got.mode != tuiFolder || got.folderPath != root {
		t.Fatalf("change folder form = mode %v, value %q", got.mode, got.folderPath)
	}
	// / opens the typed-path field; ↵ there resolves and sets exactly as the
	// prompt did before the tree replaced it.
	updated, _ = got.updateFolder(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("/")})
	got = updated.(tuiModel)
	if !got.tree.pathMode {
		t.Fatal("/ did not open the typed-path field")
	}
	got.folderPath = "project"
	updated, _ = got.updateFolder(tea.KeyMsg{Type: tea.KeyEnter})
	got = updated.(tuiModel)
	if got.mode != tuiList || got.workingDir != folder {
		t.Fatalf("launch folder = mode %v, folder %q; want %q", got.mode, got.workingDir, folder)
	}
}

func TestViewEmptyStateInvitesFirstProfile(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	view := wideModel(nil).View()
	if !strings.Contains(view, "No profiles yet") || !strings.Contains(view, "add a profile") {
		t.Fatalf("unhelpful empty state:\n%s", view)
	}
	if strings.Contains(view, "delete") {
		t.Fatalf("empty state offers keys that do nothing:\n%s", view)
	}
}

func TestViewFormShowsFieldsAndError(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.mode = tuiForm
	m.form = profileForm{name: "codex-work", provider: "codex", command: "codex", defaultArgs: "--search", notes: "work", field: 1, original: "codex-work"}
	m.setStatus(statusErr, "already exists")
	view := m.View()
	for _, want := range []string{"EDIT PROFILE", "codex-work", "name", "provider", "command", "default args", "note",
		"--search", "work", "LAUNCHES AS", "codex --search", "CODEX_HOME", "esc discard", "✗ already exists"} {
		if !strings.Contains(view, want) {
			t.Fatalf("form view is missing %q:\n%s", want, view)
		}
	}
}

func TestSaveFormPersistsDefaultArgsAndNotes(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	path, err := configPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := saveConfig(path, Config{}); err != nil {
		t.Fatal(err)
	}
	m := tuiModel{configPath: path}
	m.form = profileForm{
		name:        "codex-work",
		provider:    "codex",
		command:     "codex",
		defaultArgs: `--model "gpt 5" --search`,
		notes:       "  weekly allowance  ",
		isNew:       true,
	}
	if err := m.saveForm(); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := findProfile(cfg, "codex-work")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(profile.DefaultArgs, "|") != "--model|gpt 5|--search" || profile.Notes != "weekly allowance" {
		t.Fatalf("saved profile = %+v", profile)
	}
}

func TestSaveFormRejectsNameCollidingWithApp(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	path, err := configPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := saveConfig(path, Config{
		Profiles: []Profile{{Name: "gemini", Provider: "antigravity", Command: "gemini"}},
		Apps:     []App{{Name: "shiori", Members: []string{"gemini"}, Active: "gemini"}},
	}); err != nil {
		t.Fatal(err)
	}
	m := tuiModel{configPath: path}
	m.form = profileForm{name: "shiori", provider: "codex", command: "codex", isNew: true}
	if err := m.saveForm(); err == nil {
		t.Fatal("expected saveForm to reject a profile name that collides with an existing app")
	}
	m.form = profileForm{name: "apps", provider: "codex", command: "codex", isNew: true}
	if err := m.saveForm(); err == nil {
		t.Fatal("expected saveForm to reject the reserved name \"apps\"")
	}
}

func TestSaveFormRefusesToRenameAnAppMember(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	path, err := configPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "ai", "profiles", "gemini"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := saveConfig(path, Config{
		Profiles: []Profile{{Name: "gemini", Provider: "antigravity", Command: "gemini"}},
		Apps:     []App{{Name: "shiori", Members: []string{"gemini"}, Active: "gemini"}},
	}); err != nil {
		t.Fatal(err)
	}
	m := tuiModel{configPath: path}
	m.form = profileForm{name: "gemini-renamed", original: "gemini", provider: "antigravity", command: "gemini"}
	if err := m.saveForm(); err == nil {
		t.Fatal("expected saveForm to refuse renaming a profile used by an app")
	}
}

func TestFormAcceptsSpacesInDefaultArgsAndNotes(t *testing.T) {
	for _, field := range []int{3, 4} {
		m := tuiModel{mode: tuiForm, form: profileForm{field: field}}
		updated, _ := m.updateForm(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("first")})
		updated, _ = updated.(tuiModel).updateForm(tea.KeyMsg{Type: tea.KeySpace, Runes: []rune(" ")})
		updated, _ = updated.(tuiModel).updateForm(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("second")})
		result := updated.(tuiModel)
		got := result.formValue()
		if got != "first second" {
			t.Fatalf("field %d value = %q, want a preserved space", field, got)
		}
	}
}

func TestViewConfirmDeleteNamesProfile(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.cursor, m.mode = 1, tuiConfirmDelete
	view := m.View()
	if !strings.Contains(view, "DELETE CODEX-WORK") || !strings.Contains(view, "cannot be undone") {
		t.Fatalf("confirmation is unclear:\n%s", view)
	}
	if !strings.Contains(view, "keep") {
		t.Fatalf("confirmation lacks a cancel hint:\n%s", view)
	}
}

// The title bar names the extremes and the launch folder. On a narrow terminal
// the folder and the update notice are dropped rather than clipped into
// something unreadable, and the bar never overflows.
func TestTitleBarDropsTheFolderRatherThanOverflowing(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := tuiModel{profiles: testProfiles(), width: 46, height: 24, cursor: 1}
	m.workingDir = "/home/someone/a/very/long/working/directory/name"
	m.update = updateStatus{Known: true, Behind: 3}
	bar := m.topBarView(frameLayout(m.width, m.height))
	if strings.Contains(bar, "working/directory") {
		t.Fatalf("title bar kept a folder it had no room for:\n%s", bar)
	}
	if lipgloss.Width(bar) > 46 {
		t.Fatalf("title bar overflows the terminal (%d):\n%s", lipgloss.Width(bar), bar)
	}
	m.width = 140
	if bar := m.topBarView(frameLayout(m.width, m.height)); !strings.Contains(bar, "working/directory/name") {
		t.Fatalf("a wide title bar dropped the launch folder:\n%s", bar)
	}
}

func TestTitleBarOmitsNameWithoutProfiles(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(nil)
	if bar := m.topBarView(frameLayout(m.width, m.height)); !strings.Contains(bar, "no profiles") {
		t.Fatalf("empty title bar should still carry the count:\n%s", bar)
	}
}

func TestViewOffersUpdateOnlyWhenOneIsAvailable(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())

	m.update = updateStatus{Known: true, Behind: 3}
	if view := m.View(); !strings.Contains(view, "↑ 3 behind main  U") {
		t.Fatalf("available update is not offered:\n%s", view)
	}
	m.update = updateStatus{Known: true}
	if view := m.View(); strings.Contains(view, "behind main") {
		t.Fatalf("an up-to-date build was nagged:\n%s", view)
	}
	// A check that could not run answers through the status line when asked,
	// never by claiming an update on the main screen.
	m.update = updateStatus{Reason: "github could not be reached"}
	if view := m.View(); strings.Contains(view, "↑") {
		t.Fatalf("a failed check was rendered as an update:\n%s", view)
	}
}

// The check runs as the main screen appears, so an available update is visible
// without the user asking for it.
func TestInitChecksForUpdates(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	m := tuiModel{profiles: testProfiles()}
	if m.Init() == nil {
		t.Fatal("Init issued no commands")
	}
	updated, _ := m.Update(updateCheckedMsg{status: updateStatus{Known: true, Behind: 2}})
	if got := updated.(tuiModel).update.Behind; got != 2 {
		t.Fatalf("update status was not kept: %d", got)
	}
	// Only a check the user asked for speaks through the status line.
	if status := updated.(tuiModel).status; status != "" {
		t.Fatalf("the startup check wrote to the status line: %q", status)
	}
	forced, _ := m.Update(updateCheckedMsg{status: updateStatus{Known: true, Behind: 2}, forced: true})
	if !strings.Contains(forced.(tuiModel).status, "2 commits behind") {
		t.Fatalf("a forced check said nothing: %q", forced.(tuiModel).status)
	}
}

// The cockpit owns the alt screen, so a frame that is one line short or one
// column wide leaves the previous frame showing through underneath it.
func TestViewFillsTheTerminalExactly(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, size := range [][2]int{{149, 34}, {118, 30}, {100, 26}, {80, 24}, {70, 22}, {40, 12}, {20, 8}, {1, 5}} {
		width, height := size[0], size[1]
		m := tuiModel{profiles: testProfiles(), width: width, height: height, cursor: 1}
		lines := strings.Split(m.View(), "\n")
		if len(lines) != height {
			t.Fatalf("%dx%d rendered %d lines", width, height, len(lines))
		}
		for index, line := range lines {
			if lipgloss.Width(line) != width {
				t.Fatalf("%dx%d line %d is %d columns wide:\n%q", width, height, index, lipgloss.Width(line), line)
			}
		}
	}
}

func TestViewAddsAMarginAroundTheCockpit(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	lines := strings.Split(wideModel(testProfiles()).View(), "\n")
	if strings.TrimSpace(lines[0]) != "" {
		t.Fatalf("top margin row is not blank: %q", lines[0])
	}
	if strings.TrimSpace(lines[len(lines)-1]) != "" {
		t.Fatalf("bottom margin row is not blank: %q", lines[len(lines)-1])
	}
	content := lines[screenMarginY]
	if strings.TrimSpace(content[:screenMarginX]) != "" {
		t.Fatalf("left margin is not blank: %q", content)
	}
	if strings.TrimSpace(content[len(content)-screenMarginX:]) != "" {
		t.Fatalf("right margin is not blank: %q", content)
	}
}

// A margin reserved unconditionally would break the "exactly fills the
// terminal" contract the moment the terminal is too small to afford one —
// TestViewFillsTheTerminalExactly already covers sizes down to 1x5, so this
// just names why that keeps passing: the margin shrinks toward zero instead.
func TestViewDropsTheMarginWhenThereIsNoRoomForIt(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := tuiModel{profiles: testProfiles(), width: 1, height: 5}
	lines := strings.Split(m.View(), "\n")
	if len(lines) != 5 {
		t.Fatalf("1x5 rendered %d lines, want exactly 5", len(lines))
	}
	for index, line := range lines {
		if lipgloss.Width(line) != 1 {
			t.Fatalf("line %d is %d columns wide, want exactly 1", index, lipgloss.Width(line))
		}
	}
}

// A terminal that has not reported its size yet still has to draw something.
func TestViewAssumesASizeBeforeTheFirstResize(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	view := tuiModel{profiles: testProfiles(), cursor: 1}.View()
	if !strings.Contains(view, "codex-work") {
		t.Fatalf("unsized view dropped content:\n%s", view)
	}
	if lines := strings.Split(view, "\n"); len(lines) != assumedHeight {
		t.Fatalf("unsized view rendered %d lines, want %d", len(lines), assumedHeight)
	}
}

func TestTruncateKeepsWidthBudget(t *testing.T) {
	if got := truncate("codex-personal", 6); got != "codex…" {
		t.Fatalf("truncate = %q, want %q", got, "codex…")
	}
	if got := truncate("codex", 8); got != "codex" {
		t.Fatalf("truncate shortened a fitting value: %q", got)
	}
	if got := pad("codex", 8); got != "codex   " {
		t.Fatalf("pad = %q", got)
	}
}

func TestHijackPickerNamesSessionAndFolder(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := tuiModel{
		profiles: testProfiles(),
		width:    140,
		height:   32,
		cursor:   1,
		mode:     tuiHijack,
		instances: []profileInstance{
			{pid: 11, folder: "/work/lattice", session: instanceSession{id: "aaa", title: "Edit contacts", name: "lattice-7d"}},
			{pid: 12, folder: "/work/hub", session: instanceSession{id: "bbb", title: "Server status card"}},
		},
	}
	view := m.View()
	for _, want := range []string{"OPEN A RUNNING SESSION HERE   codex-work", "Instance 1 (PID 11)", "Edit contacts  lattice-7d", "/work/lattice", "Instance 2 (PID 12)", "Server status card", "open here"} {
		if !strings.Contains(view, want) {
			t.Fatalf("hijack picker is missing %q:\n%s", want, view)
		}
	}
}

func TestKillPickerNamesSessions(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := tuiModel{
		profiles:  testProfiles(),
		width:     140,
		height:    32,
		cursor:    1,
		mode:      tuiConfirmKill,
		instances: []profileInstance{{pid: 11, folder: "/work/lattice", session: instanceSession{id: "aaa", title: "Edit contacts"}}},
	}
	view := m.View()
	for _, want := range []string{"STOP AN INSTANCE   codex-work", "Instance 1 (PID 11)", "Edit contacts", "/work/lattice"} {
		if !strings.Contains(view, want) {
			t.Fatalf("kill picker is missing %q:\n%s", want, view)
		}
	}
}

func TestInstanceTitleDistinguishesPendingFromUnknown(t *testing.T) {
	pending := tuiModel{describing: true}
	if got := pending.instanceTitle(profileInstance{}); got != "…" {
		t.Fatalf("pending title = %q, want a placeholder while the lookup runs", got)
	}
	settled := tuiModel{}
	if got := settled.instanceTitle(profileInstance{}); got != "—" {
		t.Fatalf("unknown title = %q", got)
	}
	if got := settled.instanceTitle(profileInstance{session: instanceSession{id: "aaa"}}); got != "untitled session" {
		t.Fatalf("nameless session title = %q", got)
	}
}

func TestHijackPickerRefusesWhenNothingIsRunning(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := tuiModel{profiles: testProfiles(), width: 80, cursor: 1}
	updated, cmd := m.updateList(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("h")})
	got := updated.(tuiModel)
	if got.mode != tuiList || cmd != nil {
		t.Fatalf("hijack opened a picker with no instances: mode %v", got.mode)
	}
	if !strings.Contains(got.status, "not running") {
		t.Fatalf("status = %q, want an explanation", got.status)
	}
}

func TestDescribedInstancesReachTheOpenPicker(t *testing.T) {
	m := tuiModel{
		profiles:   testProfiles(),
		cursor:     1,
		mode:       tuiHijack,
		describing: true,
		instances:  []profileInstance{{pid: 11}},
	}
	described := []profileInstance{{pid: 11, session: instanceSession{id: "aaa", title: "Edit contacts"}}}
	updated, _ := m.Update(instancesDescribedMsg{profile: "codex-work", instances: described})
	got := updated.(tuiModel)
	if got.describing || got.instances[0].session.title != "Edit contacts" {
		t.Fatalf("picker did not take the described sessions: %+v", got.instances)
	}

	stale, _ := m.Update(instancesDescribedMsg{profile: "claude-personal", instances: described})
	if stale.(tuiModel).instances[0].session.title != "" {
		t.Fatalf("a lookup for another profile overwrote the picker")
	}
}

func TestParamsPromptCollectsArgumentsAndReportsQuoteErrors(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.cursor = 1
	updated, _ := m.updateList(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("p")})
	got := updated.(tuiModel)
	if got.mode != tuiParams {
		t.Fatalf("mode = %v, want the argument prompt", got.mode)
	}
	updated, _ = got.updateParams(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("--model")})
	updated, _ = updated.(tuiModel).updateParams(tea.KeyMsg{Type: tea.KeySpace, Runes: []rune(" ")})
	updated, _ = updated.(tuiModel).updateParams(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(`"gpt 5`)})
	got = updated.(tuiModel)
	if got.params != `--model "gpt 5` {
		t.Fatalf("typed arguments = %q", got.params)
	}
	if view := got.View(); !strings.Contains(view, "RUN WITH ARGUMENTS   codex-work") || !strings.Contains(view, "--model") {
		t.Fatalf("argument prompt does not show what was typed:\n%s", view)
	}

	updated, cmd := got.updateParams(tea.KeyMsg{Type: tea.KeyEnter})
	got = updated.(tuiModel)
	if cmd != nil || got.mode != tuiParams || !strings.Contains(got.status, "unclosed quote") {
		t.Fatalf("unclosed quote was accepted: mode %v, status %q", got.mode, got.status)
	}
}

// paramsKey sends one key to the argument prompt.
func paramsKey(t *testing.T, m tuiModel, msg tea.KeyMsg) tuiModel {
	t.Helper()
	updated, _ := m.updateParams(msg)
	return updated.(tuiModel)
}

func seedArgumentHistory(t *testing.T, history argumentHistory) {
	t.Helper()
	if err := saveArgumentHistory(history); err != nil {
		t.Fatal(err)
	}
}

// The prompt offers pinned sets and then the recent ones, whichever provider
// they ran on, and each row says which account that was.
func TestParamsPromptListsPinnedAndRecentArgumentsFromEveryProvider(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	seedArgumentHistory(t, argumentHistory{
		Pinned: []argumentSet{{Args: []string{"--search"}, Profile: "codex-work", Provider: "codex"}},
		Recent: []argumentSet{{Args: []string{"--model", "opus 5"}, Profile: "claude-personal", Provider: "claude"}},
	})
	m := wideModel(testProfiles())
	m.cursor = 1
	m = press(t, m, "p")
	view := m.View()
	for _, want := range []string{"PINNED", "RECENT", "--search", "--model 'opus 5'", "claude-personal", "claude", "ctrl-p"} {
		if !strings.Contains(view, want) {
			t.Fatalf("argument prompt is missing %q:\n%s", want, view)
		}
	}
	if strings.Index(view, "--search") > strings.Index(view, "opus 5") {
		t.Fatalf("pinned sets are not listed first:\n%s", view)
	}
}

func TestParamsPromptSaysWhatTheListIsBeforeAnythingHasRun(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := press(t, wideModel(testProfiles()), "p")
	if view := m.View(); !strings.Contains(view, "Arguments you run are kept here") {
		t.Fatalf("empty argument history has no explanation:\n%s", view)
	}
	if got := paramsKey(t, m, tea.KeyMsg{Type: tea.KeyDown}); got.argumentRow != -1 {
		t.Fatalf("down moved into an empty list: row %d", got.argumentRow)
	}
}

func TestParamsPromptRecallsARowAndGivesTheDraftBack(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	seedArgumentHistory(t, argumentHistory{
		Pinned: []argumentSet{{Args: []string{"--search"}}},
		Recent: []argumentSet{{Args: []string{"--model", "gpt 5"}}},
	})
	m := wideModel(testProfiles())
	m.cursor = 1
	m = press(t, m, "p")
	m = paramsKey(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("--half")})

	m = paramsKey(t, m, tea.KeyMsg{Type: tea.KeyDown})
	m = paramsKey(t, m, tea.KeyMsg{Type: tea.KeyDown})
	if m.argumentRow != 1 || m.params != "--model 'gpt 5'" {
		t.Fatalf("row %d recalled %q, want the recent set quoted as it parses", m.argumentRow, m.params)
	}
	if got := paramsKey(t, m, tea.KeyMsg{Type: tea.KeyDown}); got.argumentRow != 1 {
		t.Fatalf("down ran off the end of the list: row %d", got.argumentRow)
	}

	m = paramsKey(t, m, tea.KeyMsg{Type: tea.KeyUp})
	m = paramsKey(t, m, tea.KeyMsg{Type: tea.KeyUp})
	if m.argumentRow != -1 || m.params != "--half" {
		t.Fatalf("back at the field: row %d, text %q, want the draft", m.argumentRow, m.params)
	}

	// Editing a recalled set makes it a new one, detached from its row.
	m = paramsKey(t, m, tea.KeyMsg{Type: tea.KeyDown})
	m = paramsKey(t, m, tea.KeyMsg{Type: tea.KeySpace, Runes: []rune(" ")})
	if m.argumentRow != -1 || m.params != "--search " {
		t.Fatalf("typing over a recalled row: row %d, text %q", m.argumentRow, m.params)
	}
}

func TestParamsPromptPinsTheRowAndFollowsIt(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	seedArgumentHistory(t, argumentHistory{Recent: []argumentSet{
		{Args: []string{"-a"}, Profile: "claude-personal", Provider: "claude"},
		{Args: []string{"-b"}, Profile: "codex-work", Provider: "codex"},
	}})
	m := wideModel(testProfiles())
	m.cursor = 1
	m = press(t, m, "p")
	m = paramsKey(t, m, tea.KeyMsg{Type: tea.KeyDown})
	m = paramsKey(t, m, tea.KeyMsg{Type: tea.KeyDown})
	m = paramsKey(t, m, tea.KeyMsg{Type: tea.KeyCtrlP})
	if got := argumentLabels(m.arguments.Pinned); !slices.Equal(got, []string{"-b"}) || m.argumentRow != 0 {
		t.Fatalf("pinned %v with the highlight on row %d, want -b pinned and still highlighted", got, m.argumentRow)
	}
	if !strings.Contains(m.status, "pinned -b") {
		t.Fatalf("status = %q", m.status)
	}
	onDisk, err := loadArgumentHistory()
	if err != nil || !slices.Equal(argumentLabels(onDisk.Pinned), []string{"-b"}) {
		t.Fatalf("the pin was not written: %+v, %v", onDisk, err)
	}

	m = paramsKey(t, m, tea.KeyMsg{Type: tea.KeyCtrlP})
	if len(m.arguments.Pinned) != 0 || m.argumentRow != 0 || m.params != "-b" {
		t.Fatalf("second press did not undo the first: pinned %v, row %d", argumentLabels(m.arguments.Pinned), m.argumentRow)
	}
}

func TestParamsPromptPinsWhatWasTyped(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.cursor = 1
	m = press(t, m, "p")
	if got := paramsKey(t, m, tea.KeyMsg{Type: tea.KeyCtrlP}); !strings.Contains(got.status, "to pin") {
		t.Fatalf("pinning nothing: status %q", got.status)
	}
	m = paramsKey(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(`--model "gpt 5"`)})
	m = paramsKey(t, m, tea.KeyMsg{Type: tea.KeyCtrlP})
	if len(m.arguments.Pinned) != 1 || !slices.Equal(m.arguments.Pinned[0].Args, []string{"--model", "gpt 5"}) {
		t.Fatalf("pinned = %+v, want the typed set", m.arguments.Pinned)
	}
	if m.argumentRow != -1 || m.mode != tuiParams {
		t.Fatalf("pinning from the field moved on: row %d, mode %v", m.argumentRow, m.mode)
	}
	if view := m.View(); !strings.Contains(view, "never run") {
		t.Fatalf("a set pinned before running claims an account:\n%s", view)
	}
}

func TestParamsPromptRemembersTheArgumentsItLaunchedWith(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.cursor = 1
	m.workingDir = t.TempDir()
	m.now = time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	m = press(t, m, "p")
	m = paramsKey(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("--search")})
	updated, cmd := m.updateParams(tea.KeyMsg{Type: tea.KeyEnter})
	got := updated.(tuiModel)
	if got.unlock != nil {
		defer got.unlock()
	}
	if cmd == nil || got.mode != tuiList {
		t.Fatalf("the prompt did not launch: mode %v, cmd %v, status %q", got.mode, cmd != nil, got.status)
	}
	history, err := loadArgumentHistory()
	if err != nil {
		t.Fatal(err)
	}
	if len(history.Recent) != 1 {
		t.Fatalf("recent = %v, want the launched set", argumentLabels(history.Recent))
	}
	if set := history.Recent[0]; set.Profile != "codex-work" || set.Provider != "codex" || !set.Used.Equal(m.now) {
		t.Fatalf("recorded %+v, want the account it launched and when", set)
	}
}

// press sends one key to the list and returns the model it produced.
func press(t *testing.T, m tuiModel, key string) tuiModel {
	t.Helper()
	updated, _ := m.updateList(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)})
	return updated.(tuiModel)
}

// The bottom bar carries five keys; the palette is where the rest are, grouped
// by what they act on and with what each would act on right now beside it.
func TestPaletteListsEveryActionGroupedByWhatItActsOn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, key := range []string{"?", " "} {
		m := press(t, wideModel(testProfiles()), key)
		if m.mode != tuiPalette {
			t.Fatalf("%q opened mode %v, want the palette", key, m.mode)
		}
		view := m.View()
		for _, want := range []string{"CONVERSATION", "PROFILE", "PROVIDER CLI", "KIZUNA",
			"install the CLI", "update kizuna", "hand off to another account", "acting on", "esc close"} {
			if !strings.Contains(view, want) {
				t.Fatalf("palette is missing %q:\n%s", want, view)
			}
		}
	}
}

// Every action the palette offers has to be one updateList actually answers,
// otherwise the palette is documentation that drifts from the program.
func TestPaletteOnlyOffersKeysTheListHandles(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, column := range paletteColumns() {
		for _, group := range column {
			for _, action := range group.actions {
				base := wideModel(testProfiles())
				updated, cmd := base.updateList(pressedKey(action.press))
				got := updated.(tuiModel)
				// Answering means one of: opening something, saying why not, or
				// handing back work to run.
				if cmd == nil && got.mode == base.mode && got.status == "" && got.searching == base.searching &&
					got.autoSwap == base.autoSwap && got.sheet == base.sheet {
					t.Errorf("action %q (%s) does nothing in the list", action.key, action.desc)
				}
			}
		}
	}
}

// Typing a key into the palette and pressing Enter does what that key does on
// the board, and typing words narrows the list by what the actions do.
func TestPaletteRunsTheActionTypedIntoIt(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := press(t, wideModel(testProfiles()), " ")
	for _, key := range []string{"c"} {
		updated, _ := m.updatePalette(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)})
		m = updated.(tuiModel)
	}
	updated, _ := m.updatePalette(tea.KeyMsg{Type: tea.KeyEnter})
	if got := updated.(tuiModel); got.mode != tuiFolder {
		t.Fatalf("c then enter opened mode %v, want the folder prompt", got.mode)
	}

	m = press(t, wideModel(testProfiles()), " ")
	for _, key := range "mcp" {
		updated, _ := m.updatePalette(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{key}})
		m = updated.(tuiModel)
	}
	matches := m.paletteMatches()
	if len(matches) != 1 || matches[0].key != "m" {
		t.Fatalf("filtering by \"mcp\" left %+v", matches)
	}
	updated, _ = m.updatePalette(tea.KeyMsg{Type: tea.KeyEsc})
	if updated.(tuiModel).mode != tuiList {
		t.Fatal("esc did not close the palette")
	}
}

func TestPaletteFoldsToOneColumnRatherThanClipping(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := tuiModel{profiles: testProfiles(), width: 70, height: 50}
	view := press(t, m, "?").View()
	for _, want := range []string{"find", "refresh quotas and updates", "stop an instance"} {
		if !strings.Contains(view, want) {
			t.Fatalf("narrow palette lost %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "│ l      log in") {
		t.Fatalf("narrow palette kept two columns:\n%s", view)
	}
}

// Agreeing to install a CLI is not agreement to run whatever a URL serves, so
// the box has to show the command before it asks.
func TestInstallPromptNamesTheCommandItWillRun(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.cursor = 1
	m = press(t, m, "i")
	if m.mode != tuiConfirmInstall {
		t.Fatalf("mode = %v, want the install confirmation", m.mode)
	}
	view := m.View()
	for _, want := range []string{"INSTALL THE CODEX CLI", "curl -fsSL https://chatgpt.com/codex/install.sh | sh", "codex on PATH"} {
		if !strings.Contains(view, want) {
			t.Fatalf("install prompt is missing %q:\n%s", want, view)
		}
	}
	updated, cmd := m.updateInstall(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("n")})
	if got := updated.(tuiModel); got.mode != tuiList || cmd != nil {
		t.Fatalf("declining the install did not return to the list: mode %v", got.mode)
	}
}

func TestInstallPromptRefusesAProviderWithNoInstaller(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel([]Profile{{Name: "local", Provider: "homegrown", Command: "llm"}})
	m = press(t, m, "i")
	if m.mode != tuiList || !strings.Contains(m.status, "no known installer") {
		t.Fatalf("mode = %v, status = %q; want a refusal that stays on the list", m.mode, m.status)
	}
}

func TestSelfUpdatePromptNamesTheCheckoutAndItsSteps(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	checkout := fakeCheckout(t)
	t.Setenv(sourceDirEnv, checkout)

	m := wideModel(testProfiles())
	m.update = updateStatus{Known: true, Behind: 2}
	m = press(t, m, "U")
	if m.mode != tuiConfirmSelfUpdate || m.source != checkout {
		t.Fatalf("mode = %v, source = %q", m.mode, m.source)
	}
	view := m.View()
	for _, want := range []string{"UPDATE KIZUNA", "git pull --ff-only", "2 commits behind main", "reopens itself"} {
		if !strings.Contains(view, want) {
			t.Fatalf("self-update prompt is missing %q:\n%s", want, view)
		}
	}
}

// With nothing overridden, U previews the managed clone's path without
// requiring it to exist yet — ensureRepo's clone-if-missing runs only once
// the update is actually confirmed, not while just showing the checkout.
func TestSelfUpdateKeyPreviewsTheManagedCloneWithoutRequiringItToExist(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	m := press(t, wideModel(testProfiles()), "U")
	if m.mode != tuiConfirmSelfUpdate {
		t.Fatalf("mode = %v, status = %q; want the confirmation to open", m.mode, m.status)
	}
	if want := filepath.Join(root, appName, "repo"); m.source != want {
		t.Fatalf("m.source = %q, want the managed clone path %q", m.source, want)
	}
}

// AI_SOURCE_DIR is the one case previewing the checkout can still fail: an
// override pointed at something that is not actually a kizuna checkout.
func TestSelfUpdateKeyExplainsAnInvalidSourceOverride(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(sourceDirEnv, t.TempDir())
	m := press(t, wideModel(testProfiles()), "U")
	if m.mode != tuiList || !strings.Contains(m.status, "not a kizuna checkout") {
		t.Fatalf("mode = %v, status = %q; want the bad override named", m.mode, m.status)
	}
}

// A profile can be configured and logged in and still fail at launch because
// the CLI was never installed, and exec's own message names neither the
// profile nor the way out.
func TestDetailPanelSaysWhetherTheProviderCLIIsInstalled(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	// The detail column truncates the path it shows, and a temp folder is as
	// long as TMPDIR makes it: as a home it is always "~".
	binDir := t.TempDir()
	t.Setenv("HOME", binDir)
	installed := filepath.Join(binDir, "claude")
	if err := os.WriteFile(installed, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	scopePATH(t, binDir)

	m := wideModel(testProfiles())
	if view := m.View(); !strings.Contains(view, "~/claude") {
		t.Fatalf("detail panel does not say where the CLI is:\n%s", view)
	}
	m.cursor = 1
	if view := m.View(); !strings.Contains(view, "not installed — press i") {
		t.Fatalf("detail panel does not offer to install a missing CLI:\n%s", view)
	}
}

// A key list clipped to fit is missing exactly the keys nobody has learned yet,
// so a terminal too narrow for two columns gets one.
// recentTestSessions is a profile's history as the panel would have read it.
func recentTestSessions(folder string) []recordedSession {
	when := time.Date(2026, 9, 4, 11, 30, 0, 0, time.Local)
	return []recordedSession{
		{session: instanceSession{id: "aaa", title: "Edit contacts"}, folder: folder, when: when},
		{session: instanceSession{id: "bbb", title: "Server status card"}, folder: "/gone/hub", when: when.Add(-time.Hour)},
	}
}

func TestResumePickerOffersTheRecordedSessions(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.cursor = 1
	// The footer drops its last hint when the folder is long, and a temp
	// folder is as long as TMPDIR makes it: as a home it is always "~".
	folder := t.TempDir()
	t.Setenv("HOME", folder)
	m.recent = recentTestSessions(folder)
	m = press(t, m, "R")
	if m.mode != tuiRecent {
		t.Fatalf("mode = %v, want the resume picker", m.mode)
	}
	view := m.View()
	for _, want := range []string{"RESUME", "this account", "Edit contacts", "Server status card", "/gone/hub", "↵ resume in", "H hand this off instead"} {
		if !strings.Contains(view, want) {
			t.Fatalf("resume picker is missing %q:\n%s", want, view)
		}
	}
}

// The picker is two panes on a terminal with room for both: the list on the
// left and the conversation under the cursor on the right.
func TestResumePickerShowsTheConversationBesideTheList(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.cursor = 1
	m.recent = recentTestSessions(t.TempDir())
	m.mode = tuiRecent
	m.preview = sessionPreview{session: "aaa", messages: []handoffMessage{
		{fromUser: true, text: "rename the contact form"},
		{fromUser: false, text: "the form is in the detail panel"},
	}}
	view := m.View()
	for _, want := range []string{"PREVIEW", "Edit contacts", "you", "rename the contact form", "codex", "the form is in the detail panel"} {
		if !strings.Contains(view, want) {
			t.Fatalf("the preview pane is missing %q:\n%s", want, view)
		}
	}
}

// Below the width where both halves can be read the preview folds away rather
// than squeezing the list, the same way the cockpit folds a column.
func TestResumePickerFoldsThePreviewOnANarrowTerminal(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.width, m.height = 80, 30
	m.cursor = 1
	m.recent = recentTestSessions(t.TempDir())
	m.mode = tuiRecent
	m.preview = sessionPreview{session: "aaa", messages: []handoffMessage{{fromUser: true, text: "rename the contact form"}}}
	view := m.View()
	if strings.Contains(view, "PREVIEW") {
		t.Fatalf("a terminal too narrow for both halves kept the preview:\n%s", view)
	}
	if !strings.Contains(view, "Edit contacts") {
		t.Fatalf("the list itself was lost:\n%s", view)
	}
}

// Moving the cursor reads the row it lands on, off the keypress. A row already
// read is shown from the cache instead, so bouncing up and down a list does not
// re-read a transcript per press.
func TestMovingTheResumeCursorReadsTheRowItLandsOnOnce(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.cursor = 1
	m.recent = recentTestSessions(t.TempDir())
	m.mode = tuiRecent

	updated, cmd := m.updateRecent(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("j")})
	got := updated.(tuiModel)
	if cmd == nil || !got.preview.pending() {
		t.Fatalf("moving down did not start a read: cmd %v, preview %+v", cmd != nil, got.preview)
	}

	read := sessionPreview{session: "bbb", messages: []handoffMessage{{fromUser: true, text: "the status card"}}}
	updated, _ = got.Update(sessionPreviewMsg{profile: "codex-work", preview: read})
	got = updated.(tuiModel)
	if got.preview.session != "bbb" {
		t.Fatalf("preview = %+v, want the row under the cursor", got.preview)
	}

	updated, _ = got.updateRecent(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("k")})
	updated, cmd = updated.(tuiModel).updateRecent(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("j")})
	got = updated.(tuiModel)
	if cmd != nil {
		t.Fatal("a row already read was read again")
	}
	if got.preview.session != "bbb" {
		t.Fatalf("preview = %+v, want the cached read", got.preview)
	}
}

// A read lands after the keypress that started it, by which time the cursor may
// have moved. A preview shown beside the wrong row describes a session that is
// not the one about to be resumed.
func TestAPreviewLandingLateIsNotShownBesideAnotherRow(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.cursor = 1
	m.recent = recentTestSessions(t.TempDir())
	m.mode = tuiRecent

	updated, _ := m.Update(sessionPreviewMsg{profile: "codex-work",
		preview: sessionPreview{session: "bbb", messages: []handoffMessage{{fromUser: true, text: "the status card"}}}})
	got := updated.(tuiModel)
	if !got.preview.pending() {
		t.Fatalf("preview = %+v, want the stale read left out of the pane", got.preview)
	}
	if _, cached := got.previews["bbb"]; !cached {
		t.Fatal("the stale read was thrown away rather than kept for the row it belongs to")
	}
}

// The handoff picker chooses from the same list and therefore reads the same
// way: the session about to be reduced to a brief is the one shown.
func TestHandoffPickerShowsTheConversationBesideTheList(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.cursor = 1
	m.recent = recentTestSessions(t.TempDir())
	m.mode = tuiHandoff
	m.preview = sessionPreview{session: "aaa", messages: []handoffMessage{{fromUser: true, text: "rename the contact form"}}}
	view := m.View()
	for _, want := range []string{"HAND OFF", "● leaving", "PREVIEW", "rename the contact form"} {
		if !strings.Contains(view, want) {
			t.Fatalf("the handoff picker is missing %q:\n%s", want, view)
		}
	}
}

// A list longer than the pane scrolls to keep the row the keys act on in view.
func TestPickerScrollsToTheRowUnderTheCursor(t *testing.T) {
	rows := []string{"a", "b", "c", "d", "e", "f"}
	if got := windowRows(rows, 0, 3); len(got) != 3 || got[0] != "a" {
		t.Fatalf("window at the top = %q", got)
	}
	if got := windowRows(rows, 5, 3); len(got) != 3 || got[2] != "f" {
		t.Fatalf("window at the bottom = %q", got)
	}
	if got := windowRows(rows, 3, 3); len(got) != 3 || got[1] != "d" {
		t.Fatalf("window in the middle = %q, want the cursor row on it", got)
	}
	if got := windowRows(rows, 0, 9); len(got) != len(rows) {
		t.Fatalf("a list that fits was windowed anyway: %q", got)
	}
}

// With nothing recorded — an account that has not run yet, or a provider whose
// transcripts are not read — R has to stay the key that resumes rather than
// opening an empty box.
func TestResumeFallsBackToTheProviderFlowWithNothingRecorded(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.cursor = 1
	updated, cmd := m.updateList(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("R")})
	got := updated.(tuiModel)
	if cmd == nil || got.mode != tuiList {
		t.Fatalf("R with no recorded sessions did not fall back: mode %v, cmd %v", got.mode, cmd != nil)
	}
}

func TestResumePickerLaunchesTheSelectedSessionInItsFolder(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	folder := t.TempDir()
	m := wideModel(testProfiles())
	m.cursor = 1
	m.workingDir = t.TempDir()
	m.recent = recentTestSessions(folder)
	m.mode = tuiRecent

	// The second row's folder is gone, so choosing it has to say so and leave
	// the picker up rather than resume somewhere else.
	updated, _ := m.updateRecent(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("j")})
	updated, cmd := updated.(tuiModel).updateRecent(tea.KeyMsg{Type: tea.KeyEnter})
	got := updated.(tuiModel)
	if cmd != nil || got.mode != tuiRecent || !strings.Contains(got.status, "gone") {
		t.Fatalf("a missing folder was resumed anyway: mode %v, status %q", got.mode, got.status)
	}

	updated, _ = got.updateRecent(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("k")})
	updated, cmd = updated.(tuiModel).updateRecent(tea.KeyMsg{Type: tea.KeyEnter})
	got = updated.(tuiModel)
	if cmd == nil || got.mode != tuiList {
		t.Fatalf("the recorded session did not launch: mode %v, cmd %v", got.mode, cmd != nil)
	}
}

// A refresh landing while the picker is open would move the row under the
// cursor, which is the one way a picker of transcripts can resume the wrong one.
func TestOpenResumePickerKeepsItsListThroughARefresh(t *testing.T) {
	m := wideModel(testProfiles())
	m.cursor = 1
	m.recent = recentTestSessions("/work/lattice")
	m.mode = tuiRecent
	updated, _ := m.Update(cockpitLoadedMsg{profile: "codex-work", now: time.Now()})
	got := updated.(tuiModel)
	if len(got.recent) != 2 {
		t.Fatalf("a refresh emptied the open picker: %d rows", len(got.recent))
	}
	if !got.loaded {
		t.Fatal("the refresh was dropped entirely; the live panel still needs it")
	}
}

func TestRecordedFolderPrefersTheRecordedDirectory(t *testing.T) {
	folder, fallback := t.TempDir(), t.TempDir()
	got, err := recordedFolder(recordedSession{folder: folder}, fallback)
	if err != nil || got != folder {
		t.Fatalf("recordedFolder = %q, %v, want the recorded folder", got, err)
	}
	got, err = recordedFolder(recordedSession{}, fallback)
	if err != nil || got != fallback {
		t.Fatalf("a session with no folder = %q, %v, want the launch folder", got, err)
	}
	if _, err := recordedFolder(recordedSession{folder: filepath.Join(folder, "moved")}, fallback); err == nil {
		t.Fatal("a folder that no longer exists was accepted")
	}
}

// The confirmation before a handoff reads out the end of the conversation being
// moved. The head of the brief it just wrote is the same four lines every time
// and says nothing about which session this is.
func TestHandoffBriefShowsHowTheConversationEnded(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.mode = tuiHandoffBrief
	m.handoff = handoffDraft{
		source:       recordedSession{session: instanceSession{id: "aaa", title: "Widen the modals"}},
		destinations: []Profile{{Name: "codex-work", Provider: "codex"}},
		path:         "/tmp/handoffs/aaa.md",
		provider:     "claude",
		closing: []handoffMessage{
			{fromUser: true, text: "now make the picker taller"},
			{fromUser: false, text: "the body settles at the height of the taller half"},
		},
	}
	view := m.View()
	for _, want := range []string{"● brief", "codex-work", "Widen the modals", "open codex-work on the brief", "HOW IT ENDED",
		"now make the picker taller", "the body settles at the height of the taller half"} {
		if !strings.Contains(view, want) {
			t.Fatalf("the handoff brief is missing %q:\n%s", want, view)
		}
	}
}

// A conversation longer than the box says so above what is shown, rather than
// starting mid-sentence as if that were the beginning.
func TestHandoffBriefMarksAConversationItOnlyShowsTheEndOf(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.mode = tuiHandoffBrief
	m.handoff = handoffDraft{
		destinations: []Profile{{Name: "codex-work", Provider: "codex"}},
		path:         "/tmp/handoffs/aaa.md",
		provider:     "claude",
		earlier:      true,
		closing:      []handoffMessage{{fromUser: true, text: "and now ship it"}},
	}
	lines := m.endedLines(60, modalRows(frameLayout(m.width, m.height)))[1:]
	if len(lines) == 0 || lines[0] != previewCutMarker {
		t.Fatalf("closing lines = %q, want the cut marker above what is left", lines)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "and now ship it") {
		t.Fatalf("the last turn was lost to the marker: %q", lines)
	}
}

// Modals grow with the terminal rather than sitting at one width. The ceiling
// is the box's own; below it the frame decides.
func TestModalsGrowWithTheTerminal(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	narrow := modalWidth(frameLayout(96, 30), pickerModalWidth)
	wide := modalWidth(frameLayout(160, 30), pickerModalWidth)
	if narrow >= wide {
		t.Fatalf("a wider terminal did not widen the box: %d then %d", narrow, wide)
	}
	if capped := modalWidth(frameLayout(400, 30), pickerModalWidth); capped != pickerModalWidth {
		t.Fatalf("width = %d on an ultrawide, want the ceiling of %d", capped, pickerModalWidth)
	}
	if floor := modalWidth(frameLayout(20, 30), pickerModalWidth); floor != modalMinWidth {
		t.Fatalf("width = %d on a tiny terminal, want the floor of %d", floor, modalMinWidth)
	}
}

// The picker is as tall as the frame lets it be whatever is under the cursor.
// Sizing it to the conversation it is previewing means a different box for every
// row, and the row the cursor is heading for moves while it is being aimed at.
func TestPickerKeepsItsHeightAcrossRows(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.height = 60
	m.cursor = 1
	m.recent = recentTestSessions(t.TempDir())
	m.mode = tuiRecent
	frame := frameLayout(m.width, m.height)
	width, rows := modalWidth(frame, pickerModalWidth), modalRows(frame)

	m.record, m.preview = 0, sessionPreview{session: "aaa", messages: []handoffMessage{{fromUser: true, text: "rename it"}}}
	short := m.pickerBody(width, rows)
	m.record, m.preview = 1, sessionPreview{session: "bbb", messages: longTestConversation(40)}
	long := m.pickerBody(width, rows)

	if len(short) != rows || len(long) != rows {
		t.Fatalf("picker body is %d rows on a short conversation and %d on a long one, want %d for both",
			len(short), len(long), rows)
	}
}

// The same, one level up: the whole box holds its size as the cursor moves, and
// holds it when a status line appears in it as well.
func TestPickerBoxKeepsItsHeight(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.height = 60
	m.cursor = 1
	m.recent = recentTestSessions(t.TempDir())
	m.mode = tuiRecent
	frame := frameLayout(m.width, m.height)

	m.record, m.preview = 0, sessionPreview{session: "aaa", messages: []handoffMessage{{fromUser: true, text: "rename it"}}}
	_, short := boxSize(m.modalView(frame))
	m.record, m.preview = 1, sessionPreview{session: "bbb", messages: longTestConversation(40)}
	_, long := boxSize(m.modalView(frame))
	m.status, m.statusKind = "that session is already open", statusErr
	_, noted := boxSize(m.modalView(frame))

	if short != long || short != noted {
		t.Fatalf("picker box is %d rows short, %d long, %d with a status; want one height",
			short, long, noted)
	}
}

func longTestConversation(turns int) []handoffMessage {
	messages := make([]handoffMessage, 0, turns)
	for index := range turns {
		messages = append(messages, handoffMessage{
			fromUser: index%2 == 0,
			text:     "a turn long enough to wrap more than once in the pane beside the list",
		})
	}
	return messages
}

// pickerKey routes one key through the resume picker, with the named special
// keys mapped to their real messages so a test can type a query rather than a
// sequence of runes.
func pickerKey(t *testing.T, m tuiModel, key string) tuiModel {
	t.Helper()
	var msg tea.KeyMsg
	switch key {
	case "enter":
		msg = tea.KeyMsg{Type: tea.KeyEnter}
	case "esc":
		msg = tea.KeyMsg{Type: tea.KeyEsc}
	case "up":
		msg = tea.KeyMsg{Type: tea.KeyUp}
	case "down":
		msg = tea.KeyMsg{Type: tea.KeyDown}
	case "backspace":
		msg = tea.KeyMsg{Type: tea.KeyBackspace}
	default:
		msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)}
	}
	updated, _ := m.updateRecent(msg)
	return updated.(tuiModel)
}

// The picker's own search narrows by what a row says and by what it does not:
// the title, the folder, the account, and the conversation id.
func TestResumePickerSearchesTheRecordedSessions(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.cursor = 1
	m.recent = recentTestSessions(t.TempDir())
	m.mode = tuiRecent

	m = pickerKey(t, m, "/")
	for _, r := range "status" {
		m = pickerKey(t, m, string(r))
	}
	if got := len(m.visibleRecent()); got != 1 {
		t.Fatalf("filter %q matched %d rows, want 1", m.recentFilter, got)
	}
	view := m.View()
	if !strings.Contains(view, "Server status card") || strings.Contains(view, "Edit contacts") {
		t.Fatalf("the search left the wrong rows:\n%s", view)
	}
	// Enter keeps the filter and hands the keys back, matching the profile
	// list's own search, rather than resuming the row.
	m = pickerKey(t, m, "enter")
	if m.recentSearching || m.mode != tuiRecent {
		t.Fatalf("enter left the picker in mode %v, searching=%v", m.mode, m.recentSearching)
	}
	// Escape clears it and brings the whole list back.
	m = pickerKey(t, m, "/")
	m = pickerKey(t, m, "esc")
	if m.recentFilter != "" || len(m.visibleRecent()) != 2 {
		t.Fatalf("escape left filter %q over %d rows", m.recentFilter, len(m.visibleRecent()))
	}
}

// Searching by the conversation id works even though the id is only shown in
// the preview beside the list.
func TestResumePickerSearchesByConversationID(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.cursor = 1
	m.recent = recentTestSessions(t.TempDir())
	m.mode = tuiRecent

	m = pickerKey(t, m, "/")
	m = pickerKey(t, m, "b")
	m = pickerKey(t, m, "b")
	m = pickerKey(t, m, "b")
	if got := len(m.visibleRecent()); got != 1 || m.visibleRecent()[0].session.id != "bbb" {
		t.Fatalf("filter matched %+v, want only bbb", m.visibleRecent())
	}
}

// The pickers can be switched from the selected account to every account, and
// each row then names the one that recorded it.
func TestResumePickerTogglesToEveryProfile(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.cursor = 1
	m.recent = recentTestSessions(t.TempDir())
	m.recentAll = []recordedSession{
		{session: instanceSession{id: "ccc", title: "Claude personal work"}, folder: "/work/hub", profile: "claude-personal"},
	}
	m.recentAllLoaded = true
	m.mode = tuiRecent

	m = pickerKey(t, m, "a")
	if !m.pickerAll {
		t.Fatal("a did not switch the picker to all profiles")
	}
	view := m.View()
	for _, want := range []string{" all accounts ", "ACCOUNT", "Claude personal work", "claude-personal"} {
		if !strings.Contains(view, want) {
			t.Fatalf("the all-profiles picker is missing %q:\n%s", want, view)
		}
	}
	m = pickerKey(t, m, "a")
	if m.pickerAll || strings.Contains(m.View(), "Claude personal work") {
		t.Fatal("the picker did not switch back to the selected profile")
	}
}

// The preview names the conversation id in full, so the id
// `ai <profile> resume <id>` takes can be read before it is needed. The rows
// leave it out: at a glance a row is when, what, and where, and the search
// still matches the id.
func TestResumePickerPreviewNamesTheConversationID(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.cursor = 1
	m.recent = recentTestSessions(t.TempDir())
	m.mode = tuiRecent
	view := m.View()
	if !strings.Contains(view, "id aaa") {
		t.Fatalf("the preview does not name the conversation id:\n%s", view)
	}
}

// The provider is chosen from chips rather than typed, and a command still set
// to the old provider's default follows the chip; one typed by hand does not.
func TestProfileEditorCyclesTheProviderChips(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := wideModel(testProfiles())
	m.mode = tuiForm
	m.form = profileForm{name: "new", provider: "codex", command: "codex", isNew: true, field: formProviderField}
	updated, _ := m.updateForm(tea.KeyMsg{Type: tea.KeyRight})
	m = updated.(tuiModel)
	if m.form.provider != "claude" || m.form.command != "claude" {
		t.Fatalf("→ gave provider %q command %q, want claude with its default command", m.form.provider, m.form.command)
	}
	updated, _ = m.updateForm(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	if got := updated.(tuiModel); got.form.provider != "claude" {
		t.Fatalf("typing on the provider field changed it to %q", got.form.provider)
	}
	m.form.command = "/opt/my-claude"
	updated, _ = m.updateForm(tea.KeyMsg{Type: tea.KeyLeft})
	m = updated.(tuiModel)
	if m.form.provider != "codex" || m.form.command != "/opt/my-claude" {
		t.Fatalf("← gave provider %q command %q, want codex and the typed command kept", m.form.provider, m.form.command)
	}
	if view := m.View(); !strings.Contains(view, "LAUNCHES AS") || !strings.Contains(view, "/opt/my-claude") {
		t.Fatalf("the editor does not show what it launches:\n%s", view)
	}
}

// A row handed off resumes where its work went, under the account it went to;
// reopening the finished source under the account that ran out is what the
// handoff was for avoiding.
func TestResumeFollowsAHandoffToWhereTheWorkWent(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	folder := t.TempDir()
	m := wideModel(testProfiles())
	m.workingDir = t.TempDir()
	source := recordedSession{session: instanceSession{id: "aaa"}, folder: folder, profile: "claude-personal"}
	m.lineage = map[string]lineageLink{"aaa": {SourceSessionID: "aaa", SourceProfile: "claude-personal",
		TargetProfile: "codex-work", TargetSessionID: "bbb", Folder: folder}}

	target, err := m.resumeTarget(source)
	if err != nil || target.session.id != "bbb" || target.profile != "codex-work" || target.folder != folder {
		t.Fatalf("resumeTarget = %+v, %v, want bbb under codex-work in %s", target, err, folder)
	}
	plain := recordedSession{session: instanceSession{id: "ccc"}, folder: folder}
	if got, err := m.resumeTarget(plain); err != nil || got.session.id != "ccc" {
		t.Fatalf("a row never handed off = %+v, %v, want itself", got, err)
	}

	m.lineage["aaa"] = lineageLink{SourceSessionID: "aaa", TargetProfile: "codex-work", Folder: folder}
	if _, err := m.resumeTarget(source); err == nil || !strings.Contains(err.Error(), "not found yet") {
		t.Fatalf("an unresolved handoff = %v, want it reported", err)
	}
	m.lineage["aaa"] = lineageLink{SourceSessionID: "aaa", TargetProfile: "gone", TargetSessionID: "bbb"}
	if _, err := m.resumeTarget(source); err == nil || !strings.Contains(err.Error(), "no longer a profile") {
		t.Fatalf("a handoff to a deleted profile = %v, want it reported", err)
	}
}

// The board resolves a handoff's conversation only while the destination is
// expanded, so resuming resolves it on the spot rather than refusing.
func TestResumeResolvesAnUnresolvedHandoff(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	folder := t.TempDir()
	brief := filepath.Join(t.TempDir(), "HANDOFF.md")
	if err := os.WriteFile(brief, []byte("# Handoff: the work\n"), 0600); err != nil {
		t.Fatal(err)
	}
	writeClaudeSession(t, root, "claude-personal", "-work", "ddd",
		`{"type":"user","cwd":"`+folder+`","message":{"content":[{"type":"text","text":"Read `+brief+` and continue"}]}}`)
	link := lineageLink{When: time.Now(), SourceProfile: "codex-work", SourceSessionID: "src",
		TargetProfile: "claude-personal", Folder: folder, Brief: brief}
	if err := appendLineage(link); err != nil {
		t.Fatal(err)
	}
	m := wideModel(testProfiles())
	m.lineage = handedOff(readLineage())

	target, err := m.resumeTarget(recordedSession{session: instanceSession{id: "src"}, profile: "codex-work"})
	if err != nil || target.session.id != "ddd" || target.profile != "claude-personal" {
		t.Fatalf("resumeTarget = %+v, %v, want the conversation the brief opened", target, err)
	}
	if got := handedOff(readLineage())["src"].TargetSessionID; got != "ddd" {
		t.Fatalf("the resolution was not recorded: %q", got)
	}
}

// Enter on a handed-off row whose destination cannot be named says so and
// keeps the picker up; O still reopens the row itself, and the footer names
// both.
func TestResumePickerOffersTheSourceBesideTheHandoff(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	folder := t.TempDir()
	m := wideModel(testProfiles())
	m.cursor = 1
	m.workingDir = t.TempDir()
	m.recent = []recordedSession{{session: instanceSession{id: "aaa", title: "the work"}, folder: folder}}
	m.lineage = map[string]lineageLink{"aaa": {SourceSessionID: "aaa", TargetProfile: "claude-personal"}}
	m.mode = tuiRecent

	view := strings.Join(m.recentPicker(140, 20), "\n")
	if !strings.Contains(view, "resume on claude-personal") || !strings.Contains(view, "open this one") {
		t.Fatalf("the footer does not say where Enter goes:\n%s", view)
	}

	updated, cmd := m.updateRecent(tea.KeyMsg{Type: tea.KeyEnter})
	got := updated.(tuiModel)
	if cmd != nil || got.mode != tuiRecent || !strings.Contains(got.status, "O opens this one") {
		t.Fatalf("an unresolved handoff resumed anyway: mode %v, status %q", got.mode, got.status)
	}
	updated, cmd = got.updateRecent(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("O")})
	if got := updated.(tuiModel); cmd == nil || got.mode != tuiList {
		t.Fatalf("O did not reopen the row itself: mode %v, status %q", got.mode, got.status)
	}
}
