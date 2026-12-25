package main

import (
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
	"unicode"
)

const (
	appName = "kizuna"
	// legacyAppName is what kizuna was called until 2026-10: the command, the
	// config directory and the prefix of every variable below. migrate.go moves
	// what it finds under that name, and the lookups that read a session's
	// environment still accept it from sessions an older binary launched.
	legacyAppName = "ai"
	// deepSeekKeyEnv is the API key OpenCode reads for the DeepSeek provider.
	deepSeekKeyEnv = "DEEPSEEK_API_KEY"
	// geminiKeyEnv is the optional API key Antigravity reads when its profile
	// settings select the Gemini API provider.
	geminiKeyEnv = "GEMINI_API_KEY"
	// Antigravity has no config-home override and otherwise prefers the shared
	// desktop keyring on Linux. Its profile gets a private HOME and no D-Bus
	// session so agy uses the token file beneath that home instead.
	antigravityHomeEnv  = "HOME"
	antigravityDBusEnv  = "DBUS_SESSION_BUS_ADDRESS"
	antigravityCacheEnv = "XDG_CACHE_HOME"
	// profileNameEnv and profileProviderEnv identify the profile to whatever
	// runs inside the launched session.
	profileNameEnv     = "KIZUNA_PROFILE"
	profileProviderEnv = "KIZUNA_PROVIDER"
	// instanceDirEnv points the session at its own instance directory, which
	// is where its inbox lives (see peers.go).
	instanceDirEnv = "KIZUNA_INSTANCE_DIR"
	// configHomeEnv carries the launcher's own config base into the session.
	// An OpenCode launch repoints XDG_CONFIG_HOME at the profile, so a
	// `kizuna` started inside it would otherwise look for profiles.json there.
	configHomeEnv = "KIZUNA_CONFIG_HOME"
)

// legacyEnvName is the name a variable had before the rename: KIZUNA_PROFILE
// was AI_PROFILE. Sessions launched by an older binary carry only that one,
// and they run until they are closed, so the lookups below read it as well.
func legacyEnvName(name string) string {
	if rest, ok := strings.CutPrefix(name, "KIZUNA_"); ok {
		return "AI_" + rest
	}
	return name
}

// sessionEnv reads one of kizuna's own variables, falling back to the name an
// older binary exported.
func sessionEnv(name string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return os.Getenv(legacyEnvName(name))
}

type Profile struct {
	Name        string   `json:"name"`
	Provider    string   `json:"provider"`
	Command     string   `json:"command"`
	DefaultArgs []string `json:"default_args,omitempty"`
	// DefaultEnv is NAME=value pairs a launch sets when nothing else has; see
	// env.go.
	DefaultEnv []string `json:"default_env,omitempty"`
	Notes      string   `json:"notes,omitempty"`
	// Indicator names the mechanism that tells the user which profile owns the
	// screen once the CLI starts. Empty means none; see indicator.go.
	Indicator string `json:"indicator,omitempty"`
	// TmuxShim launches the profile under ranma's tmux shim when it is started
	// in a ranma pane, so programs that open tmux panes open ranma ones; see
	// ranma.go.
	TmuxShim bool `json:"tmux_shim,omitempty"`
	// Presets are this profile's named launch variants, beside its provider's;
	// see presets.go.
	Presets []Preset `json:"presets,omitempty"`
}

type Config struct {
	Profiles []Profile `json:"profiles"`
	Apps     []App     `json:"apps"`
	Settings Settings  `json:"settings"`
	// ProviderPresets are the launch variants every profile of a provider
	// offers, keyed by provider; see presets.go.
	ProviderPresets map[string][]Preset `json:"provider_presets,omitempty"`
}

// App groups several profiles under one name so something outside kizuna
// that holds a static path to a profile's state directory (rather than going
// through `kizuna run`) can be repointed at a different member without editing
// its own config. See app.go.
type App struct {
	Name    string   `json:"name"`
	Members []string `json:"members"`
	Active  string   `json:"active"`
}

// Settings are the preferences that belong to the launcher rather than to any
// one profile.
type Settings struct {
	// AutoSwap hands a session over without asking where to or checking what
	// the brief says: the account with the most quota left wins and the brief
	// goes out as generated. Off by default, and deliberately so — the wrong
	// destination spends the wrong subscription under the wrong identity, and
	// that is not a mistake the tool can notice on the user's behalf.
	AutoSwap bool `json:"auto_swap"`
}

func main() {
	migrateLegacyConfig(os.Stderr)
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		var status exitStatus
		if errors.As(err, &status) {
			if status.err != nil {
				fmt.Fprintln(os.Stderr, "error:", status.err)
			}
			os.Exit(status.code)
		}
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		info, err := os.Stdin.Stat()
		if err != nil || info.Mode()&os.ModeCharDevice == 0 {
			usage(stdout)
			return nil
		}
		return runTUI()
	}
	configPath, err := configPath()
	if err != nil {
		return err
	}
	cfg, err := loadConfig(configPath)
	if err != nil {
		return err
	}
	// Power-offs, term kills, and SIGKILLs never run an exit merge. Reclaim
	// those stray stores now, before anything else touches the profiles. A
	// command asked for JSON keeps stdout for the JSON alone, so a script's
	// parser never meets a note.
	notes := stdout
	if wantsJSON(args) {
		notes = stderr
	}
	for _, note := range reclaimStrayIsolatedInstances(cfg) {
		fmt.Fprintln(notes, note)
	}

	switch args[0] {
	case "profile":
		return profileCommand(args[1:], &cfg, configPath, stdout)
	case "app":
		return appCommand(args[1:], &cfg, configPath, stdout)
	case "preset":
		return presetCommand(args[1:], &cfg, configPath, stdout)
	case "mcp":
		return mcpCommand(args[1:], cfg, stdout)
	case "skill":
		return skillCommand(args[1:], cfg, stdout)
	case "run":
		flags, rest, err := parseLaunchFlags(args[1:])
		if err != nil {
			return err
		}
		if len(rest) < 1 {
			return errors.New("usage: kizuna run [-p|--plain] [--preset <name>] <profile> [command arguments...]")
		}
		profile, err := resolveProfile(cfg, rest[0])
		if err != nil {
			return err
		}
		return launchFlagged(cfg, profile, flags, rest[1:], stdout, stderr)
	case "login":
		if len(args) != 2 {
			return errors.New("usage: kizuna login <profile>")
		}
		profile, err := resolveProfile(cfg, args[1])
		if err != nil {
			return err
		}
		return launchExclusive(profile, loginArgs(profile.Provider), stdout, stderr)
	case "update":
		if len(args) != 2 {
			return errors.New("usage: kizuna update <profile>")
		}
		profile, err := resolveProfile(cfg, args[1])
		if err != nil {
			return err
		}
		return launchUpdate(profile, stdout, stderr)
	case "install":
		if len(args) != 2 {
			return errors.New("usage: kizuna install <profile|provider>")
		}
		install, err := installTarget(cfg, args[1])
		if err != nil {
			return err
		}
		return installProviderCLI(install, stdout, stderr)
	case "self-update":
		return selfUpdateCommand(args[1:], stdout, stderr)
	case "env":
		if len(args) != 2 {
			return errors.New("usage: kizuna env <profile>")
		}
		profile, err := resolveProfile(cfg, args[1])
		if err != nil {
			return err
		}
		for _, value := range profileEnv(profile) {
			fmt.Fprintln(stdout, value)
		}
		return nil
	case "integrate":
		if len(args) >= 2 && args[1] == "list" {
			if len(args) > 3 {
				return errors.New("usage: kizuna integrate list [profile]")
			}
			profiles := cfg.Profiles
			if len(args) == 3 {
				profile, err := resolveProfile(cfg, args[2])
				if err != nil {
					return err
				}
				profiles = []Profile{profile}
			}
			integrateList(profiles, machineIntegrationEnv(), stdout)
			return nil
		}
		rest, off := takeFlag(args[1:], "--off")
		known := len(rest) == 2 && (rest[0] == "openusage" || rest[0] == "statusline" || rest[0] == "ranma" || rest[0] == "messaging")
		if !known || (off && rest[0] != "ranma" && rest[0] != "messaging") {
			return errors.New("usage: kizuna integrate <openusage|statusline|ranma|messaging> <profile> (ranma and messaging take --off), or kizuna integrate list [profile]")
		}
		profile, err := resolveProfile(cfg, rest[1])
		if err != nil {
			return err
		}
		if rest[0] == "messaging" {
			return integrateMessaging(profile, off, stdout)
		}
		if rest[0] == "ranma" {
			return setTmuxShim(profile, !off, &cfg, configPath, stdout)
		}
		if rest[0] == "statusline" {
			return installIndicator(profile, &cfg, configPath, stdout)
		}
		if !supportsOpenUsage(profile.Provider) {
			return fmt.Errorf("OpenUsage has no %s integration", profile.Provider)
		}
		return launchExternal("openusage", []string{"integrations", "install", openUsageIntegration(profile.Provider)}, profile, stdout, stderr)
	case "compact":
		return compactCommand(cfg, args[1:], stdout)
	case "peers":
		return peersCommand(cfg, args[1:], stdout)
	case "search":
		return searchCommand(cfg, args[1:], stdout, stderr)
	case "resume-all":
		return resumeAllCommand(cfg, args[1:], stdout)
	case "send":
		return sendCommand(cfg, args[1:], os.Stdin, stdout)
	case "inbox":
		return inboxCommand(cfg, args[1:], os.Stdin, stdout)
	case "watchdog":
		return watchdogCommand(cfg, args[1:], stdout)
	case "goal":
		return goalCommand(cfg, args[1:], stdout)
	case "kumiko":
		return kumikoCommand(cfg, configPath, args[1:], stdout)
	case "queue":
		return queueCommand(args[1:], stdout, stderr)
	case "usage":
		return usageCommand(cfg, args[1:], time.Now(), stdout)
	case "path":
		path, err := profileRoot()
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, path)
		return nil
	case "version", "--version":
		return versionCommand(stdout)
	case "help", "--help", "-h":
		usage(stdout)
		return nil
	default:
		// A profile or app name is the most useful thing to do with a bare
		// argument. Keep all named commands above reserved, so this shorthand
		// cannot make an existing command ambiguous. The plain flag may precede
		// the profile, as it does after `run`.
		flags, rest, err := parseLaunchFlags(args)
		if err != nil {
			return err
		}
		if len(rest) == 0 {
			return errors.New("usage: kizuna [-p|--plain] [--preset <name>] <profile> [command arguments...]")
		}
		profile, err := resolveProfile(cfg, rest[0])
		if err != nil {
			return fmt.Errorf("unknown command, profile, or app %q; try 'kizuna help'", rest[0])
		}
		return launchFlagged(cfg, profile, flags, rest[1:], stdout, stderr)
	}
}

func profileCommand(args []string, cfg *Config, path string, stdout io.Writer) error {
	if len(args) == 0 || args[0] == "list" {
		profiles := append([]Profile(nil), cfg.Profiles...)
		sort.Slice(profiles, func(i, j int) bool { return profiles[i].Name < profiles[j].Name })
		for _, profile := range profiles {
			fmt.Fprintf(stdout, "%s\t%s\t%s\n", profile.Name, profile.Provider, profile.Command)
		}
		return nil
	}
	if args[0] == "export" {
		if len(args) != 3 {
			return errors.New("usage: kizuna profile export <profile> <bundle.age>")
		}
		profile, err := findProfile(*cfg, args[1])
		if err != nil {
			return err
		}
		return exportProfile(profile, args[2], stdout)
	}
	if args[0] == "import" {
		if len(args) != 2 {
			return errors.New("usage: kizuna profile import <bundle.age>")
		}
		return importProfile(args[1], cfg, path, stdout)
	}
	if args[0] == "clone" {
		rest, withState := takeFlag(args[1:], "--with-state")
		if len(rest) != 2 {
			return errors.New("usage: kizuna profile clone <profile> <name> [--with-state]")
		}
		return cloneProfile(rest[0], rest[1], withState, cfg, path, stdout)
	}
	if args[0] != "add" || len(args) < 3 || len(args) > 4 {
		return errors.New("usage: kizuna profile add <name> <provider> [command]")
	}
	name, provider := args[1], args[2]
	if !validName(name) {
		return fmt.Errorf("invalid profile name %q; use letters, numbers, dots, dashes, or underscores", name)
	}
	if err := checkNameAvailable(*cfg, name); err != nil {
		return err
	}
	command := defaultCommand(provider)
	if len(args) == 4 {
		command = args[3]
	}
	if command == "" {
		return fmt.Errorf("unsupported provider %q; provide an explicit command", provider)
	}
	root, err := profileRoot()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(root, name), 0700); err != nil {
		return err
	}
	cfg.Profiles = append(cfg.Profiles, Profile{Name: name, Provider: provider, Command: command})
	if err := saveConfig(path, *cfg); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "created %s (%s)\n", name, provider)
	return nil
}

func launch(profile Profile, args []string, plain bool, stdout, stderr io.Writer) error {
	return launchProfileCommand(profile.Command, profileRunArgs(profile, args, plain), plain, nil, profile, stdout, stderr)
}

// launchFlags are the words that may come before the profile name on a launch.
// They come before it so they can never be mistaken for the provider's own
// flags after it, opencode's `-p` among them.
type launchFlags struct {
	plain  bool
	preset string
}

func parseLaunchFlags(args []string) (launchFlags, []string, error) {
	var flags launchFlags
	for len(args) > 0 {
		switch {
		case isPlainFlag(args[0]):
			flags.plain, args = true, args[1:]
		case args[0] == "--preset":
			if len(args) < 2 {
				return flags, nil, errors.New("--preset needs a preset name")
			}
			flags.preset, args = args[1], args[2:]
		case strings.HasPrefix(args[0], "--preset="):
			flags.preset, args = strings.TrimPrefix(args[0], "--preset="), args[1:]
		default:
			return flags, args, nil
		}
	}
	return flags, args, nil
}

// launchFlagged launches a profile as its flags ask. A preset's arguments go
// in front of whatever was typed after the profile, and its variables are
// passed as if typed, so they win as the p prompt's do. With --plain the
// preset is still applied; only the stored defaults are dropped.
func launchFlagged(cfg Config, profile Profile, flags launchFlags, args []string, stdout, stderr io.Writer) error {
	if flags.preset == "" {
		if _, isResume := parseResumeRequest(args); isResume {
			return resumeProfile(profile, args, stdout, stderr)
		}
		return launch(profile, args, flags.plain, stdout, stderr)
	}
	preset, err := findPreset(cfg, profile, flags.preset)
	if err != nil {
		return err
	}
	if _, isResume := parseResumeRequest(args); isResume {
		return errors.New("--preset starts a new session; resume one without it")
	}
	full := append(append([]string(nil), preset.Args...), args...)
	return launchProfileCommand(profile.Command, profileRunArgs(profile, full, flags.plain), flags.plain, preset.Env, profile, stdout, stderr)
}

func launchExclusive(profile Profile, args []string, stdout, stderr io.Writer) error {
	return launchExternal(profile.Command, args, profile, stdout, stderr)
}

func launchUpdate(profile Profile, stdout, stderr io.Writer) error {
	args, err := updateArgs(profile.Provider)
	if err != nil {
		return err
	}
	before := profileInstalls(profile)
	cmd := exec.Command(profile.Command, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	if warning := shadowWarning(profile.Command, before, profileInstalls(profile)); warning != "" {
		fmt.Fprintln(stderr, "warning: "+warning)
	}
	return nil
}

// profileRunArgs places a profile's default arguments into a launch. They
// configure the session the CLI is about to start, so they must follow the
// subcommand that starts it: `opencode run --auto …`, not `opencode --auto run
// …`, which the CLI rejects before it ever reaches the subcommand.
//
// When the first word that is not a flag names a subcommand this launcher knows
// (see subcommands.go):
//
//   - a subcommand that starts a session takes the defaults right after it;
//   - a subcommand that manages state — `opencode models`, `claude mcp` — takes
//     none at all, because they would be foreign flags to it.
//
// With no such word — a bare interactive launch, only flags, or a prompt that
// is not a subcommand — the defaults lead, as they always have.
//
// The plain flag drops the defaults entirely, so the caller's arguments are the
// whole command line.
func profileRunArgs(profile Profile, args []string, plain bool) []string {
	provided := append([]string(nil), args...)
	if plain || len(profile.DefaultArgs) == 0 {
		return provided
	}
	index := subcommandIndex(provided)
	if index < 0 {
		return append(append([]string(nil), profile.DefaultArgs...), provided...)
	}
	known, takesDefaults := subcommandDisposition(profile.Provider, provided[index])
	if !known {
		return append(append([]string(nil), profile.DefaultArgs...), provided...)
	}
	if !takesDefaults {
		return provided
	}
	result := make([]string, 0, len(provided)+len(profile.DefaultArgs))
	result = append(result, provided[:index+1]...)
	result = append(result, profile.DefaultArgs...)
	return append(result, provided[index+1:]...)
}

// isPlainFlag reports whether a word opens a launch with no default arguments.
func isPlainFlag(arg string) bool {
	return arg == "-p" || arg == "--plain"
}

// parseArguments accepts shell-style quoting for convenience in the TUI, but
// deliberately performs no expansion or command evaluation. The parsed values
// are passed straight to exec.Command as individual arguments.
func parseArguments(value string) ([]string, error) {
	words, err := splitWords(value)
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, len(words))
	for _, word := range words {
		args = append(args, word.text)
	}
	return args, nil
}

// word is one word of a typed line. assignment says whether it reads as
// NAME=value the way a shell would take it: the name and its = unquoted and
// unescaped, so 'FOO=1' and FOO\=1 stay arguments.
type word struct {
	text       string
	assignment bool
}

func splitWords(value string) ([]word, error) {
	var words []word
	var current strings.Builder
	var quote rune
	escaped, started := false, false
	// equals is where the first bare = landed, and plain whether everything
	// before it was typed bare; together they decide assignment.
	equals, plain := -1, true
	finish := func() {
		text := current.String()
		words = append(words, word{text: text, assignment: plain && equals > 0 && validEnvName(text[:equals])})
		current.Reset()
		started, equals, plain = false, -1, true
	}
	quoted := func(char rune) {
		if equals < 0 {
			plain = false
		}
		current.WriteRune(char)
		started = true
	}
	for _, char := range value {
		if escaped {
			quoted(char)
			escaped = false
			continue
		}
		if char == '\\' && quote != '\'' {
			escaped = true
			started = true
			continue
		}
		if quote != 0 {
			if char == quote {
				quote = 0
				started = true
			} else {
				quoted(char)
			}
			continue
		}
		switch {
		case char == '\'' || char == '"':
			quote = char
			started = true
		case unicode.IsSpace(char):
			if started {
				finish()
			}
		default:
			if char == '=' && equals < 0 {
				equals = current.Len()
			}
			current.WriteRune(char)
			started = true
		}
	}
	if escaped {
		return nil, errors.New("default arguments end with an incomplete escape")
	}
	if quote != 0 {
		return nil, errors.New("default arguments contain an unclosed quote")
	}
	if started {
		finish()
	}
	return words, nil
}

func formatArguments(args []string) string {
	formatted := make([]string, len(args))
	for index, arg := range args {
		if arg != "" && strings.IndexFunc(arg, func(char rune) bool {
			return unicode.IsSpace(char) || strings.ContainsRune(`'"\\`, char)
		}) == -1 {
			formatted[index] = arg
			continue
		}
		formatted[index] = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
	}
	return strings.Join(formatted, " ")
}

func launchExternal(command string, args []string, profile Profile, stdout, stderr io.Writer) error {
	signals := forwardSignals()
	defer signals.stop()
	workdir, err := ensureProfileState(profile)
	if err != nil {
		return err
	}
	cmd := exec.Command(command, withOpenCodeStandalone(profile, command, args)...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Env = launchEnvironment(profile, workdir, workdir, os.Environ())
	return runLockedCommand(cmd, workdir, sessionTitle(profile), signals)
}

func runLockedCommand(cmd *exec.Cmd, workdir, title string, signals *signalForwarder) error {
	lockDir, unlock, err := acquireExclusiveRunLock(workdir)
	if err != nil {
		return err
	}
	return runCommandWithLock(cmd, lockDir, unlock, title, false, signals, nil)
}

func launchProfileCommand(command string, args []string, plain bool, typed []string, profile Profile, stdout, stderr io.Writer) error {
	// Before the lock: seeding an OpenCode instance can take seconds.
	signals := forwardSignals()
	defer signals.stop()
	workdir, err := ensureProfileState(profile)
	if err != nil {
		return err
	}
	cmd := exec.Command(command, withOpenCodeStandalone(profile, command, args)...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	lockDir, unlock, err := acquireProfileRunLock(profile, workdir)
	if err != nil {
		return err
	}
	// The environment depends on the lock directory: an isolated OpenCode
	// instance points its data/state homes at the instance, not the profile.
	cmd.Env = withLaunchEnv(launchEnvironment(profile, workdir, lockDir, os.Environ()), profile, plain, typed)
	refreshInboxMod(profile)
	// A fresh OpenCode store holds no sessions; bring in the one being reopened.
	prepareOpenCodeInstance(profile, workdir, lockDir, commandFolder(cmd), args, stderr)
	cmd, err = wrapLaunch(cmd, profile, lockDir)
	if err != nil {
		unlock()
		return err
	}
	var restore *Profile
	if restorable(profile, args) {
		restore = &profile
	}
	return runCommandWithLock(cmd, lockDir, unlock, sessionTitle(profile), headlessLaunch(profile.Provider, args), signals, restore)
}

// restore names the profile of a launch worth reopening after a power cut
// (restore.go), nil for one that is not.
func runCommandWithLock(cmd *exec.Cmd, lockDir string, unlock func() string, title string, headless bool, signals *signalForwarder, restore *Profile) error {
	defer func() {
		if note := unlock(); note != "" {
			fmt.Fprintln(os.Stderr, note)
		}
	}()
	// A no-op unless this launch was wrapped; the socket outlives the tmux
	// server that created it.
	defer stopTmuxServer(lockDir)
	restoreTitle := markTerminalTitle(cmd.Stdout, title)
	defer restoreTitle()
	if err := cmd.Start(); err != nil {
		return err
	}
	signals.attach(cmd.Process)
	if err := setProfileChildPID(lockDir, cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	_ = setProfileInstanceMeta(lockDir, commandFolder(cmd), headless, cmd.Env, launchingInstanceID())
	if restore == nil {
		return cmd.Wait()
	}
	ledger := startRestoreLedger(*restore, lockDir, cmd.Process.Pid, commandFolder(cmd), cmd.Env)
	err := cmd.Wait()
	ledger.finish(cutOff(signals.stopSignal(), systemStopping))
	return err
}

// commandFolder reports where a command will run. An empty Dir means the
// current directory is inherited, which is what a plain CLI launch does.
func commandFolder(cmd *exec.Cmd) string {
	if cmd.Dir != "" {
		return cmd.Dir
	}
	folder, err := os.Getwd()
	if err != nil {
		return ""
	}
	return folder
}

func openUsageIntegration(provider string) string {
	switch provider {
	case "claude":
		return "claude_code"
	case "deepseek":
		return "opencode"
	default:
		return provider
	}
}

func loginArgs(provider string) []string {
	switch provider {
	case "codex":
		return []string{"login"}
	case "claude", "antigravity":
		return nil
	case "opencode":
		return []string{"auth", "login"}
	default:
		return nil
	}
}

// resumeArgs reopens a provider's previous conversation. Codex spells it as a
// subcommand and Claude as a flag; Antigravity and OpenCode continue the most
// recent conversation in the current workspace instead.
func resumeArgs(provider string) ([]string, error) {
	switch provider {
	case "claude":
		return []string{"--resume"}, nil
	case "codex":
		return []string{"resume"}, nil
	case "antigravity", "opencode", "deepseek":
		return []string{"--continue"}, nil
	default:
		return nil, fmt.Errorf("provider %q has no resume command", provider)
	}
}

// reopenArgs reopens one exact conversation, whether it was found on a running
// instance or read back out of a transcript. Without a session id it falls back
// to the most recent session, which for Claude, Antigravity, and OpenCode is
// scoped to the folder the command runs in — which is why every caller runs it
// in the folder the session belongs to, not in the launcher's own.
func reopenArgs(provider string, session instanceSession) ([]string, error) {
	switch provider {
	case "claude":
		if session.id != "" {
			return []string{"--resume", session.id}, nil
		}
		return []string{"--continue"}, nil
	case "codex":
		if session.id != "" {
			return []string{"resume", session.id}, nil
		}
		return []string{"resume", "--last"}, nil
	case "antigravity":
		if session.id != "" {
			return []string{"--conversation", session.id}, nil
		}
		return []string{"--continue"}, nil
	case "opencode":
		if session.id != "" {
			return []string{"--session", session.id}, nil
		}
		return []string{"--continue"}, nil
	case "deepseek":
		// deepseek runs through the opencode binary but not its isolated
		// XDG_DATA_HOME (profileEnv only sets that for case "opencode"), so
		// there is no per-profile session store to look an id up in.
		return []string{"--continue"}, nil
	default:
		return nil, fmt.Errorf("provider %q cannot reopen a session by id", provider)
	}
}

func updateArgs(provider string) ([]string, error) {
	switch provider {
	case "claude", "codex", "antigravity":
		return []string{"update"}, nil
	case "opencode", "deepseek":
		return []string{"upgrade"}, nil
	default:
		return nil, fmt.Errorf("provider %q has no supported updater", provider)
	}
}

// profileEnv builds the launch environment for a profile: the provider's own
// state locations, followed by AI_PROFILE and AI_PROVIDER so a shell prompt, a
// CLI statusline, or a status bar inside the session can name the account in
// use. The two markers are set for every provider, including those with no
// isolated state directory of their own.
func profileEnv(profile Profile) []string {
	var env []string
	if root, err := profileRoot(); err == nil {
		dir := filepath.Join(root, profile.Name)
		switch profile.Provider {
		case "codex":
			env = append(env, "CODEX_HOME="+filepath.Join(dir, "codex"))
		case "claude":
			env = append(env, "CLAUDE_CONFIG_DIR="+filepath.Join(dir, "claude"))
		case "antigravity":
			home := filepath.Join(dir, "home")
			env = append(env,
				antigravityHomeEnv+"="+home,
				antigravityDBusEnv+"=",
				antigravityCacheEnv+"="+filepath.Join(home, ".cache"),
			)
		case "opencode":
			env = append(env,
				"XDG_CONFIG_HOME="+filepath.Join(dir, "config"),
				"XDG_DATA_HOME="+filepath.Join(dir, "data"),
				"XDG_STATE_HOME="+filepath.Join(dir, "state"),
			)
		}
	}
	return append(env, profileNameEnv+"="+profile.Name, profileProviderEnv+"="+profile.Provider)
}

type authState int

const (
	authUnknown authState = iota
	authMissing
	authPresent
	authAPIKey
)

// profileAuthState reports whether a profile has credentials by testing for
// the credential file each CLI writes or an explicitly configured API key.
// Credential contents are never opened, so this answers "has this profile
// logged in at least once", not "is the token still valid" — an expired token
// still reads as present.
func profileAuthState(profile Profile) authState {
	root, err := profileRoot()
	if err != nil {
		return authUnknown
	}
	dir := filepath.Join(root, profile.Name)
	var candidates []string
	switch profile.Provider {
	case "codex":
		candidates = []string{filepath.Join(dir, "codex", "auth.json")}
	case "claude":
		candidates = []string{filepath.Join(dir, "claude", ".credentials.json")}
	case "antigravity":
		settings := filepath.Join(dir, "home", ".gemini", "antigravity-cli", "settings.json")
		if jsonStringField(settings, "modelProvider") == "gemini" {
			if os.Getenv(geminiKeyEnv) != "" {
				return authAPIKey
			}
			return authMissing
		}
		candidates = []string{filepath.Join(dir, "home", ".gemini", "antigravity-cli", "antigravity-oauth-token")}
	case "opencode":
		candidates = []string{filepath.Join(dir, "data", "opencode", "auth.json")}
	case "deepseek":
		// DeepSeek runs through OpenCode but authenticates with an API key
		// taken from the environment, so there is no per-profile credential
		// file to look for.
		if os.Getenv(deepSeekKeyEnv) != "" {
			return authAPIKey
		}
		return authMissing
	default:
		return authUnknown
	}
	for _, candidate := range candidates {
		if _, err := os.Stat(candidate); err == nil {
			return authPresent
		}
	}
	return authMissing
}

// profileModel reports the model a profile will use on its next launch, or an
// empty string when the provider offers no discoverable answer. Only each CLI's
// own settings and state files are read — never a credential file — so this
// stays inside the promise that kizuna does not open stored tokens.
func profileModel(profile Profile) string {
	root, err := profileRoot()
	if err != nil {
		return ""
	}
	dir := filepath.Join(root, profile.Name)
	switch profile.Provider {
	case "codex":
		return tomlTopLevelString(filepath.Join(dir, "codex", "config.toml"), "model")
	case "claude":
		return jsonModelField(filepath.Join(dir, "claude", "settings.json"))
	case "opencode":
		// The state file records the model last picked in the TUI, which is what
		// OpenCode restores on start; the config default only applies until then.
		if model := openCodeRecentModel(filepath.Join(dir, "state", "opencode", "model.json")); model != "" {
			return model
		}
		for _, name := range []string{"opencode.json", "opencode.jsonc"} {
			if model := jsonModelField(filepath.Join(dir, "config", "opencode", name)); model != "" {
				return model
			}
		}
	}
	return ""
}

// tomlTopLevelString reads one quoted top-level key without a TOML parser.
// Scanning stops at the first table header so a same-named key inside a
// [section] cannot be mistaken for the global setting.
func tomlTopLevelString(path, key string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			break
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		name, value, found := strings.Cut(line, "=")
		if !found || strings.TrimSpace(name) != key {
			continue
		}
		return strings.Trim(strings.TrimSpace(value), `"'`)
	}
	return ""
}

func jsonModelField(path string) string {
	return jsonStringField(path, "model")
}

func jsonStringField(path, key string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(sanitizeJSONC(data), &settings); err != nil {
		return ""
	}
	var value string
	if err := json.Unmarshal(settings[key], &value); err != nil {
		return ""
	}
	return value
}

func openCodeRecentModel(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var state struct {
		Recent []struct {
			ProviderID string `json:"providerID"`
			ModelID    string `json:"modelID"`
		} `json:"recent"`
	}
	if err := json.Unmarshal(data, &state); err != nil || len(state.Recent) == 0 {
		return ""
	}
	recent := state.Recent[0]
	if recent.ModelID == "" {
		return ""
	}
	if recent.ProviderID == "" {
		return recent.ModelID
	}
	return recent.ProviderID + "/" + recent.ModelID
}

// sanitizeJSONC strips the comments and trailing commas that OpenCode accepts
// in opencode.jsonc so encoding/json can read it. Bytes inside string literals
// are copied through untouched, keeping values such as URLs intact.
func sanitizeJSONC(data []byte) []byte {
	out := make([]byte, 0, len(data))
	var inString, escaped bool
	for index := 0; index < len(data); index++ {
		char := data[index]
		if inString {
			out = append(out, char)
			switch {
			case escaped:
				escaped = false
			case char == '\\':
				escaped = true
			case char == '"':
				inString = false
			}
			continue
		}
		switch {
		case char == '"':
			inString = true
		case char == '/' && index+1 < len(data) && data[index+1] == '/':
			for index < len(data) && data[index] != '\n' {
				index++
			}
			continue
		case char == '/' && index+1 < len(data) && data[index+1] == '*':
			for index += 2; index+1 < len(data) && !(data[index] == '*' && data[index+1] == '/'); index++ {
			}
			index++
			continue
		case char == ',':
			next := index + 1
			for next < len(data) && (data[next] == ' ' || data[next] == '\t' || data[next] == '\n' || data[next] == '\r') {
				next++
			}
			if next < len(data) && (data[next] == '}' || data[next] == ']') {
				continue
			}
		}
		out = append(out, char)
	}
	return out
}

func ensureProfileState(profile Profile) (string, error) {
	root, err := profileRoot()
	if err != nil {
		return "", err
	}
	workdir := filepath.Join(root, profile.Name)
	if err := os.MkdirAll(workdir, 0700); err != nil {
		return "", err
	}
	switch profile.Provider {
	case "codex":
		err = os.MkdirAll(filepath.Join(workdir, "codex"), 0700)
	case "claude":
		err = os.MkdirAll(filepath.Join(workdir, "claude"), 0700)
	case "antigravity":
		err = os.MkdirAll(filepath.Join(workdir, "home"), 0700)
	case "opencode":
		for _, directory := range []string{"config", "data", "state"} {
			if err = os.MkdirAll(filepath.Join(workdir, directory), 0700); err != nil {
				break
			}
		}
	}
	if err != nil {
		return "", err
	}
	return workdir, nil
}

func cleanEnvironment(values []string) []string {
	blocked := map[string]bool{
		"CODEX_HOME": true, "CLAUDE_CONFIG_DIR": true,
		"XDG_CONFIG_HOME": true, "XDG_DATA_HOME": true, "XDG_STATE_HOME": true,
	}
	for _, name := range []string{profileNameEnv, profileProviderEnv, instanceDirEnv, configHomeEnv} {
		blocked[name], blocked[legacyEnvName(name)] = true, true
	}
	result := make([]string, 0, len(values))
	for _, value := range values {
		key, _, _ := strings.Cut(value, "=")
		if !blocked[key] {
			result = append(result, value)
		}
	}
	return result
}

// launchEnvironment removes state selectors inherited from an outer AI CLI
// and then applies this profile's selectors. Antigravity needs three additional
// removals before its private HOME and empty D-Bus address are appended; doing
// that here avoids changing HOME for every other provider. An isolated
// OpenCode instance (lockDir carrying a seed receipt) points its data and
// state homes at the instance while keeping the profile's config tree.
func launchEnvironment(profile Profile, workdir, lockDir string, values []string) []string {
	cleaned := cleanEnvironment(values)
	if profile.Provider == "antigravity" {
		cleaned = withoutEnv(cleaned, antigravityHomeEnv)
		cleaned = withoutEnv(cleaned, antigravityDBusEnv)
		cleaned = withoutEnv(cleaned, antigravityCacheEnv)
	}
	markers := []string{profileNameEnv + "=" + profile.Name, profileProviderEnv + "=" + profile.Provider}
	if lockDir != "" {
		markers = append(markers, instanceDirEnv+"="+lockDir)
	}
	if base, err := configBase(); err == nil {
		markers = append(markers, configHomeEnv+"="+base)
	}
	if usesIsolatedDataDir(profile) && isIsolatedInstanceDir(lockDir) {
		return append(cleaned, append(markers,
			"XDG_CONFIG_HOME="+filepath.Join(workdir, "config"),
			"XDG_DATA_HOME="+filepath.Join(lockDir, "data"),
			"XDG_STATE_HOME="+filepath.Join(lockDir, "state"),
		)...)
	}
	return append(cleaned, append(markers, profileEnv(profile)...)...)
}

func defaultCommand(provider string) string {
	switch provider {
	case "codex":
		return "codex"
	case "claude":
		return "claude"
	case "antigravity":
		return "agy"
	case "opencode":
		return "opencode"
	case "deepseek":
		return "opencode"
	default:
		return ""
	}
}

func findProfile(cfg Config, name string) (Profile, error) {
	for _, profile := range cfg.Profiles {
		if profile.Name == name {
			return profile, nil
		}
	}
	return Profile{}, fmt.Errorf("profile %q not found", name)
}

// configBase is the directory kizuna's own files live under, normally the user's
// config dir. Inside a launched session that redirects XDG_CONFIG_HOME into a
// profile, the launcher's base (configHomeEnv) wins instead. It is trusted only
// while XDG_CONFIG_HOME really sits inside that base's profiles, so a stray
// variable cannot point a test, or a shell that set its own XDG_CONFIG_HOME,
// at the real profiles.
func configBase() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	// A session an older binary launched points XDG_CONFIG_HOME through the
	// legacy directory, which is a link to the current one once migrated.
	if home := sessionEnv(configHomeEnv); home != "" && home != base &&
		(pathInside(base, filepath.Join(home, appName, "profiles")) || pathInside(base, filepath.Join(home, legacyAppName, "profiles"))) {
		return home, nil
	}
	return base, nil
}

func pathInside(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func configPath() (string, error) {
	base, err := configBase()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, appName, "profiles.json"), nil
}

func profileRoot() (string, error) {
	base, err := configBase()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, appName, "profiles"), nil
}

func loadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Config{}, nil
	}
	if err != nil {
		return Config{}, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("read %s: %w", path, err)
	}
	return cfg, nil
}

func saveConfig(path string, cfg Config) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".profiles-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func validName(value string) bool {
	if value == "" {
		return false
	}
	for _, char := range value {
		if (char < 'a' || char > 'z') && (char < 'A' || char > 'Z') && (char < '0' || char > '9') && char != '-' && char != '_' && char != '.' {
			return false
		}
	}
	return true
}

// wantsJSON reports whether the command line asks for machine-readable output.
func wantsJSON(args []string) bool {
	for _, arg := range args {
		if arg == "--json" {
			return true
		}
	}
	return false
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "kizuna - isolated local profiles for AI CLI accounts")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  kizuna                                      interactive profile TUI")
	fmt.Fprintln(w, "  kizuna profile add <name> <provider> [command]")
	fmt.Fprintln(w, "  kizuna profile list")
	fmt.Fprintln(w, "  kizuna profile export <profile> <bundle.age>")
	fmt.Fprintln(w, "  kizuna profile import <bundle.age>")
	fmt.Fprintln(w, "  kizuna profile clone <profile> <name> [--with-state]")
	fmt.Fprintln(w, "                                          same setup, no credentials")
	fmt.Fprintln(w, "  kizuna app add <name> <member> [member...]  group profiles under one app name")
	fmt.Fprintln(w, "  kizuna app member add <app> <profile>...    widen an app's roster")
	fmt.Fprintln(w, "  kizuna app member remove <app> <profile>... narrow it; never the active member")
	fmt.Fprintln(w, "  kizuna app use <app> <member>               switch which member an app resolves to")
	fmt.Fprintln(w, "  kizuna app list")
	fmt.Fprintln(w, "  kizuna app path <app>                       stable path to paste into another app's config")
	fmt.Fprintln(w, "  kizuna mcp list <profile>")
	fmt.Fprintln(w, "  kizuna mcp copy <source> <destination> [server...] [--replace]")
	fmt.Fprintln(w, "  kizuna skill list <profile>")
	fmt.Fprintln(w, "  kizuna skill copy <source> <destination> [skill...] [--replace]")
	fmt.Fprintln(w, "  kizuna login <profile>")
	fmt.Fprintln(w, "  kizuna install <profile|provider>           install the provider's own CLI")
	fmt.Fprintln(w, "  kizuna update <profile>")
	fmt.Fprintln(w, "  kizuna compact <profile>                    drop an opencode store's sync event log, vacuum it")
	fmt.Fprintln(w, "  kizuna self-update                          rebuild from ~/.config/ai/repo, reopen")
	fmt.Fprintln(w, "  kizuna run <profile> [arguments...]")
	fmt.Fprintln(w, "  kizuna <profile> [arguments...]             shorthand for ai run")
	fmt.Fprintln(w, "  kizuna run -p <profile> [arguments...]      run with no default arguments")
	fmt.Fprintln(w, "  kizuna -p <profile> [arguments...]          shorthand, same flag")
	fmt.Fprintln(w, "  kizuna --preset <name> <profile> [args...]  launch once with a preset (also after run)")
	fmt.Fprintln(w, "  kizuna preset list|add|rm|hide              named launch variants; see doc/presets.md")
	fmt.Fprintln(w, "  kizuna run <profile> resume [session-id]")
	fmt.Fprintln(w, "  kizuna <profile> resume [session-id]        reopen a recent conversation")
	fmt.Fprintln(w, "  kizuna env <profile>")
	fmt.Fprintln(w, "  kizuna resume-all [--busy] [-n] [--forget]  after a power cut, reopen every session it killed, each in its ranma workspace")
	fmt.Fprintln(w, "  kizuna usage [--json] [profile|app]         quota left per window, from each profile's own cache (exit 0 known, 2 no such profile, 3 stale, 4 unknown)")
	fmt.Fprintln(w, "  kizuna peers [--json] [repo]                every running agent: where it works, busy or idle, its pane")
	fmt.Fprintln(w, "  kizuna search [--print|--json] <query>      find past conversations, in every account, by what was said in them")
	fmt.Fprintln(w, "  kizuna send [--type|--no-type] <id> [text]  leave a running agent a message (text from stdin if left out)")
	fmt.Fprintln(w, "  kizuna inbox [--peek] [id]                  read this agent's messages")
	fmt.Fprintln(w, "  kizuna watchdog <id|self> --idle 30m [text] nudge an agent left idle past a deadline (--off, --list, --install)")
	fmt.Fprintln(w, "  kizuna goal \"<one line>\"                   say what this agent is working for, for peers and Kumiko")
	fmt.Fprintln(w, "  kizuna kumiko --list                        requests agents posted in Kumiko (--install tells them when one is answered)")
	fmt.Fprintln(w, "  kizuna queue run <name> [--slots N] -- <cmd> wait for a slot in a named queue, then run (ls lists them)")
	fmt.Fprintln(w, "  kizuna queue push <remote> <branch>         push through that branch's queue: fetch, rebase, push")
	fmt.Fprintln(w, "  kizuna queue name <remote> <branch>         print the name of that branch's queue")
	fmt.Fprintln(w, "  kizuna mcp serve                            the same, and search, as an MCP server")
	fmt.Fprintln(w, "  kizuna integrate openusage <profile>")
	fmt.Fprintln(w, "  kizuna integrate statusline <profile>       show the profile inside the CLI")
	fmt.Fprintln(w, "  kizuna integrate ranma <profile> [--off]    in a ranma pane, open tmux panes (agent teams) as ranma panes")
	fmt.Fprintln(w, "  kizuna integrate messaging <profile> [--off] let its agents find and message the others")
	fmt.Fprintln(w, "  kizuna integrate list [profile]             what each profile has, and what it could have")
	fmt.Fprintln(w, "  kizuna path")
	fmt.Fprintln(w, "  kizuna version                              build revision and update check")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Providers with isolated state: codex, claude, antigravity, opencode, deepseek")
	fmt.Fprintln(w, "Concurrent runs: codex, claude, antigravity, and opencode (opencode runs each instance on a private data copy that merges back on exit)")
}
