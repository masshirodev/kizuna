package main

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
)

// A preset is a named variant of a launch: `ultra [haiku]` is the `ultra`
// profile started once with `--model haiku`, its stored defaults untouched.
// Presets come from two places. A provider's presets apply to every profile of
// that provider, which is where `haiku` belongs: it means the same thing on
// every Claude account. A profile's own presets add to those, replace one of
// the same name in place, or hide one the account cannot use. See
// doc/presets.md.
type Preset struct {
	Name string   `json:"name"`
	Env  []string `json:"env,omitempty"`
	Args []string `json:"args,omitempty"`
	// Hide, on a profile's preset, drops the provider's preset of that name
	// from this profile. It means nothing on a provider's own preset.
	Hide bool `json:"hide,omitempty"`
}

// line is the preset as the p prompt would read it.
func (preset Preset) line() string {
	return formatLaunchLine(preset.Env, preset.Args)
}

// profilePresets is what the board cycles through for a profile: the
// provider's presets in their order, each replaced in place by the profile's
// preset of the same name or dropped if that one hides it, then the profile's
// own in theirs.
func profilePresets(providerPresets map[string][]Preset, profile Profile) []Preset {
	own := map[string]Preset{}
	for _, preset := range profile.Presets {
		own[preset.Name] = preset
	}
	var result []Preset
	taken := map[string]bool{}
	for _, preset := range providerPresets[profile.Provider] {
		if override, ok := own[preset.Name]; ok {
			taken[preset.Name] = true
			if override.Hide {
				continue
			}
			preset = override
		}
		result = append(result, preset)
	}
	for _, preset := range profile.Presets {
		if taken[preset.Name] || preset.Hide {
			continue
		}
		result = append(result, preset)
	}
	return result
}

// findPreset is the profile's preset of that name, as the board would offer it.
func findPreset(cfg Config, profile Profile, name string) (Preset, error) {
	presets := profilePresets(cfg.ProviderPresets, profile)
	for _, preset := range presets {
		if preset.Name == name {
			return preset, nil
		}
	}
	if len(presets) == 0 {
		return Preset{}, fmt.Errorf("%s has no presets", profile.Name)
	}
	names := make([]string, len(presets))
	for index, preset := range presets {
		names[index] = preset.Name
	}
	return Preset{}, fmt.Errorf("%s has no preset %q (it has %s)", profile.Name, name, strings.Join(names, ", "))
}

// withPreset is the profile as a launch with the preset would start it: its
// defaults with the preset's arguments placed against them by the same rule
// the p prompt uses, and its default env with the preset's names replacing
// theirs. It is for showing a launch; the real one passes the preset's env as
// typed env, which also wins over the shell's.
func withPreset(profile Profile, preset Preset) Profile {
	view := profile
	view.DefaultArgs = profileRunArgs(profile, preset.Args, false)
	view.DefaultEnv = nil
	for _, entry := range profile.DefaultEnv {
		if name, _, _ := strings.Cut(entry, "="); !hasEnv(preset.Env, name) {
			view.DefaultEnv = append(view.DefaultEnv, entry)
		}
	}
	view.DefaultEnv = append(view.DefaultEnv, preset.Env...)
	return view
}

// validPresetName keeps a name usable both on the board, between brackets,
// and on a command line, after --preset.
func validPresetName(name string) error {
	if name == "" {
		return errors.New("a preset needs a name")
	}
	if strings.ContainsAny(name, " \t[]=") {
		return fmt.Errorf("preset name %q cannot hold spaces, brackets or =", name)
	}
	if strings.HasPrefix(name, "-") {
		return fmt.Errorf("preset name %q cannot start with -", name)
	}
	return nil
}

// splitLaunchWords is parseLaunchLine for words the shell has already split:
// leading NAME=value words are env, everything from the first other word on is
// arguments.
func splitLaunchWords(words []string) (env, args []string) {
	index := 0
	for index < len(words) {
		name, _, ok := strings.Cut(words[index], "=")
		if !ok || !validEnvName(name) {
			break
		}
		index++
	}
	return append([]string(nil), words[:index]...), append([]string(nil), words[index:]...)
}

// putPreset adds a preset to a list, or replaces the one of the same name
// where it stands so the board's order does not shift under an edit.
func putPreset(presets []Preset, preset Preset) []Preset {
	for index := range presets {
		if presets[index].Name == preset.Name {
			presets[index] = preset
			return presets
		}
	}
	return append(presets, preset)
}

func dropPreset(presets []Preset, name string) ([]Preset, bool) {
	for index := range presets {
		if presets[index].Name == name {
			return append(presets[:index:index], presets[index+1:]...), true
		}
	}
	return presets, false
}

const presetUsage = `usage:
  kizuna preset list [profile]
  kizuna preset add --provider <provider> <name> [NAME=value...] [arguments...]
  kizuna preset add --profile <profile> <name> [NAME=value...] [arguments...]
  kizuna preset rm --provider <provider> <name>
  kizuna preset rm --profile <profile> <name>
  kizuna preset hide <profile> <name>`

// presetScope is where a preset command writes: one provider's list, or one
// profile's.
type presetScope struct {
	provider string
	profile  int
}

func parsePresetScope(args []string, cfg Config) (presetScope, []string, error) {
	if len(args) < 2 {
		return presetScope{}, nil, errors.New(presetUsage)
	}
	switch args[0] {
	case "--provider":
		if defaultCommand(args[1]) == "" {
			return presetScope{}, nil, fmt.Errorf("unknown provider %q", args[1])
		}
		return presetScope{provider: args[1], profile: -1}, args[2:], nil
	case "--profile":
		for index, profile := range cfg.Profiles {
			if profile.Name == args[1] {
				return presetScope{profile: index}, args[2:], nil
			}
		}
		return presetScope{}, nil, fmt.Errorf("profile %q not found", args[1])
	}
	return presetScope{}, nil, errors.New(presetUsage)
}

func (scope presetScope) presets(cfg *Config) []Preset {
	if scope.profile >= 0 {
		return cfg.Profiles[scope.profile].Presets
	}
	return cfg.ProviderPresets[scope.provider]
}

func (scope presetScope) set(cfg *Config, presets []Preset) {
	if scope.profile >= 0 {
		cfg.Profiles[scope.profile].Presets = presets
		return
	}
	if cfg.ProviderPresets == nil {
		cfg.ProviderPresets = map[string][]Preset{}
	}
	if len(presets) == 0 {
		delete(cfg.ProviderPresets, scope.provider)
		return
	}
	cfg.ProviderPresets[scope.provider] = presets
}

// stand is the profile a preset in this scope is checked against. A
// provider's preset applies to profiles not made yet, and the variables
// kizuna owns depend only on the provider, so any name stands for them.
func (scope presetScope) stand(cfg *Config) Profile {
	if scope.profile >= 0 {
		return cfg.Profiles[scope.profile]
	}
	return Profile{Name: "preset", Provider: scope.provider}
}

func (scope presetScope) describe(cfg *Config) string {
	if scope.profile >= 0 {
		return "profile " + cfg.Profiles[scope.profile].Name
	}
	return "every " + scope.provider + " profile"
}

func presetCommand(args []string, cfg *Config, configPath string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New(presetUsage)
	}
	switch args[0] {
	case "list":
		return presetList(args[1:], *cfg, stdout)
	case "add":
		scope, rest, err := parsePresetScope(args[1:], *cfg)
		if err != nil {
			return err
		}
		if len(rest) == 0 {
			return errors.New(presetUsage)
		}
		if err := validPresetName(rest[0]); err != nil {
			return err
		}
		env, launchArgs := splitLaunchWords(rest[1:])
		// Typed at p, one of kizuna's own variables is warned about and allowed,
		// for that launch. Stored, it would take every launch of the preset out
		// of the profile's isolation, so it is refused as a default is.
		if owned := ownedNamesIn(scope.stand(cfg), env); len(owned) > 0 {
			return fmt.Errorf("%s keeps the profile isolated and is kizuna's own; a preset cannot set it", strings.Join(owned, ", "))
		}
		if len(env) == 0 && len(launchArgs) == 0 {
			return errors.New("a preset needs arguments or variables to differ from the plain launch")
		}
		preset := Preset{Name: rest[0], Env: env, Args: launchArgs}
		scope.set(cfg, putPreset(scope.presets(cfg), preset))
		if err := saveConfig(configPath, *cfg); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "preset %s for %s: %s\n", preset.Name, scope.describe(cfg), preset.line())
		return nil
	case "rm":
		scope, rest, err := parsePresetScope(args[1:], *cfg)
		if err != nil {
			return err
		}
		if len(rest) != 1 {
			return errors.New(presetUsage)
		}
		presets, found := dropPreset(scope.presets(cfg), rest[0])
		if !found {
			return fmt.Errorf("%s has no preset %q", scope.describe(cfg), rest[0])
		}
		scope.set(cfg, presets)
		if err := saveConfig(configPath, *cfg); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "removed preset %s from %s\n", rest[0], scope.describe(cfg))
		return nil
	case "hide":
		if len(args) != 3 {
			return errors.New(presetUsage)
		}
		scope, _, err := parsePresetScope([]string{"--profile", args[1]}, *cfg)
		if err != nil {
			return err
		}
		profile := cfg.Profiles[scope.profile]
		found := false
		for _, preset := range cfg.ProviderPresets[profile.Provider] {
			found = found || preset.Name == args[2]
		}
		if !found {
			return fmt.Errorf("%s has no %s preset %q to hide", profile.Provider, profile.Provider, args[2])
		}
		scope.set(cfg, putPreset(scope.presets(cfg), Preset{Name: args[2], Hide: true}))
		if err := saveConfig(configPath, *cfg); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "hid preset %s from %s; 'kizuna preset rm --profile %s %s' brings it back\n", args[2], profile.Name, profile.Name, args[2])
		return nil
	}
	return errors.New(presetUsage)
}

// presetList prints the provider presets, then each profile's, or, given a
// profile, exactly what its board row cycles through.
func presetList(args []string, cfg Config, stdout io.Writer) error {
	if len(args) > 1 {
		return errors.New(presetUsage)
	}
	if len(args) == 1 {
		profile, err := resolveProfile(cfg, args[0])
		if err != nil {
			return err
		}
		presets := profilePresets(cfg.ProviderPresets, profile)
		if len(presets) == 0 {
			fmt.Fprintf(stdout, "%s has no presets\n", profile.Name)
			return nil
		}
		for _, preset := range presets {
			fmt.Fprintf(stdout, "%s [%s]  %s\n", profile.Name, preset.Name, preset.line())
		}
		return nil
	}
	providers := make([]string, 0, len(cfg.ProviderPresets))
	for provider := range cfg.ProviderPresets {
		providers = append(providers, provider)
	}
	sort.Strings(providers)
	printed := false
	for _, provider := range providers {
		for _, preset := range cfg.ProviderPresets[provider] {
			fmt.Fprintf(stdout, "%s (every profile)  [%s]  %s\n", provider, preset.Name, preset.line())
			printed = true
		}
	}
	for _, profile := range sortedProfiles(cfg.Profiles) {
		for _, preset := range profile.Presets {
			if preset.Hide {
				fmt.Fprintf(stdout, "%s  [%s]  hidden\n", profile.Name, preset.Name)
			} else {
				fmt.Fprintf(stdout, "%s  [%s]  %s\n", profile.Name, preset.Name, preset.line())
			}
			printed = true
		}
	}
	if !printed {
		fmt.Fprintln(stdout, "no presets; add one with 'kizuna preset add --provider claude haiku --model haiku'")
	}
	return nil
}
