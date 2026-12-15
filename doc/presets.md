# Presets

A preset is a named variant of a launch. With a `haiku` preset, the `ultra` row on the
board can become `ultra [haiku]` for a single quick question: Enter starts
`ultra` once with `--model haiku`, and the next plain Enter starts it exactly as
before. A preset never writes to a profile's default arguments. Back to the
[README](../README.md).

## Where presets come from

There are two kinds, and a profile offers both:

- **A provider's presets** apply to every profile of that provider. `haiku`
  means the same on every Claude account, so you define it once, under
  `claude`, and each Claude profile has it, including the ones you make later.
- **A profile's own presets** add to the provider's. A profile preset with the
  same name as a provider preset replaces it for that profile, in the same
  place in the cycle. A profile can also **hide** a provider preset, for an
  account whose plan does not include that model.

So a profile's presets are its provider's, in the order they were added, with
each one replaced or hidden as the profile says, followed by the profile's own.

A preset is a launch line in the syntax the `p` prompt uses
([launch-env.md](launch-env.md)): leading `NAME=value` words are environment,
everything after them is arguments. The arguments are placed against the
profile's stored defaults by the same rule as arguments typed at `p`
([profiles.md](profiles.md#default-arguments-and-notes)), and the variables
count as typed for this launch, so they beat the shell's and the defaults'.

## On the board

| Key | Does |
| --- | --- |
| `→` | the next preset: `ultra` → `ultra [haiku]` → `ultra [fable]` → `ultra` |
| `←` | the previous one, the same way round |
| Enter | launch the variant shown, once |
| `p` | open the argument prompt holding the preset's line, to run as it is or add to |

The selected row shows the chosen preset after the name, and the expansion
under it (MODEL, RUNS, ENV) describes the launch Enter would start, not the
stored one. The preset is dropped when the cursor leaves the row and after a
launch, so a row always comes back as the plain profile. The bottom bar shows
`←→ preset` only on a row that has presets. `h` and `l` are not aliases for the
arrows here, because the board already uses them to open a live instance and to
log in.

A launch with a preset is not added to the `p` prompt's recent list: the preset
already gives it a name. One run through `p` is recorded as usual.

## On the command line

```sh
kizuna preset add --provider claude haiku --model haiku
kizuna preset add --provider claude fable --model claude-fable-5-2
kizuna preset add --profile ultra review --permission-mode plan
kizuna preset add --profile ultra quiet DISABLE_TELEMETRY=1
kizuna preset hide max fable        # max's plan has no Fable
kizuna preset list                  # every provider's and profile's presets
kizuna preset list ultra            # exactly what ultra's row cycles through
kizuna preset rm --provider claude haiku
kizuna preset rm --profile max fable   # also undoes a hide
```

The words after the name are already split by your shell, so quote them as you
would on any command line. `add` with a name that already exists replaces that
preset where it stands, so the board's order does not move.

A launch from the command line takes a preset with `--preset`, before the
profile name and so never mixed up with the CLI's own flags after it:

```sh
kizuna --preset haiku ultra
kizuna run --preset haiku ultra "one quick question"
kizuna -p --preset haiku ultra      # the preset, without the stored defaults
```

Arguments after the profile name follow the preset's. `--preset` starts a new
session, so it is refused with `resume`.

## What a preset cannot do

- **Set one of kizuna's own variables.** `CLAUDE_CONFIG_DIR`, `CODEX_HOME`,
  the XDG directories, `KIZUNA_PROFILE` and the rest are what keep a profile
  isolated. Typed at `p` they are allowed with a warning, for that one launch;
  stored, they would take every launch of the preset out of the profile's
  isolation, so `preset add` refuses them, as the profile editor refuses them
  as defaults.
- **Be named with spaces, brackets, `=`, or a leading `-`.** The name is shown
  between brackets on the board and passed after `--preset`.
- **Be empty.** A preset with no arguments and no variables would be the plain
  launch under another name.

## Storage

Presets live in `profiles.json`: a provider's under `provider_presets`, keyed
by provider, and a profile's in its own `presets`. A hide is a profile preset
with `"hide": true`.

```json
{
  "profiles": [
    { "name": "max", "provider": "claude", "command": "claude",
      "presets": [{ "name": "fable", "hide": true }] }
  ],
  "provider_presets": {
    "claude": [
      { "name": "haiku", "args": ["--model", "haiku"] },
      { "name": "fable", "args": ["--model", "claude-fable-5-2"] }
    ]
  }
}
```

Presets cannot be edited from the TUI yet. That needs a box of its own, and
the brief for it is [briefs/PRESETS-EDITOR.md](briefs/PRESETS-EDITOR.md).
