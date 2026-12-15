# Brief: editing presets in the TUI

Repository: https://github.com/masshirodev/kizuna (public). It's my repository and my
GitHub account is connected to claude.ai, so attach it to this session
yourself with read-only access (you never need to write to it), then make a
shallow clone and read the code. A plain `git clone` or `gh` has no
credentials here, so don't start there. If attaching is refused, ask me once
to approve it rather than designing from this brief alone, and ask me for the
files only if that fails too.

Read these first:

- `doc/presets.md`: what a preset is, its two scopes, and the board keys.
- `doc/tui.md`: the board, "Typing in a field", and the `p` prompt with its
  pinned sets.
- `cmd/kizuna/presets.go`: the model, and the CLI that edits it today.
- `cmd/kizuna/cockpit.go` and `cmd/kizuna/expansion.go`: the board row and the
  expansion under it, where the preset tag and the variant's command are drawn.
- `cmd/kizuna/integrationsbox.go` and `updateShare` in `cmd/kizuna/tui.go`: the
  two existing two-pane boxes, which this one should look like it belongs with.

This brief is for Claude Design. It is not a plan, and nothing below is built.
Card: `c204` ("Launch presets: per-provider and per-profile, cycled with ← →").

## What exists

kizuna's board lists AI CLI accounts (profiles), one row each. A **preset** is
a named one-launch variant of a profile: `ultra [haiku]` is the `ultra`
account started once with `--model haiku`. On the board, ← → cycle the
selected row through its presets, the row reads `ultra [haiku]` with the tag
in cyan, and the expansion under the row describes the variant's command.
Enter launches it once. See `doc/presets.md` for the model.

Presets come from two scopes:

- **provider presets**, shared by every profile of a provider (`claude`,
  `codex`, `opencode`, `antigravity`);
- **profile presets**, which add to those, replace one of the same name, or
  hide one.

Today they can only be edited from the command line
(`kizuna preset add|rm|hide|list`).

## What is wanted

A box, opened from the board, for seeing and editing the selected profile's
presets without leaving the TUI. It has to answer these questions at a glance:

1. Which presets does this row cycle through, and in what order?
2. Where does each one come from: the provider (shared) or this profile?
   Which provider presets has this profile replaced or hidden?
3. What will each one actually run? That is the full command line, with the
   profile's defaults placed, as the `p` prompt's preview shows it.

It has to do these things:

- add a preset, choosing its scope (this profile, or every profile of the
  provider), its name, and its launch line (`NAME=value` words, then
  arguments, the `p` syntax);
- edit a preset's line or name;
- remove one, or hide a provider preset for this profile only, and undo the
  hide;
- reorder, if the design finds that worth a key (the CLI has no reorder:
  order is the order of adding).

Editing a provider preset changes every profile of that provider. The box
must make that plain before the change is saved, for example by naming the
other profiles it reaches.

## Constraints

- The existing visual language: the board's dark canvas, the accent violet for
  the selection, info cyan for the preset tag, labelled fields in the
  `NOTE / RUNS / ENV` style of the expansion, boxes like the share (`m` / `s`)
  and integrations (`I`) boxes, two panes where one is a list and the other
  explains the row under the cursor.
- Text fields follow "Typing in a field" in `doc/tui.md` (caret editing, the
  same keys everywhere).
- Free keys on the board to open it are limited. Candidates: `P`, or opening it
  from the palette only. `h` and `l` are taken (open live, log in).
- kizuna's own variables (`CLAUDE_CONFIG_DIR`, `CODEX_HOME`, the XDG ones,
  `KIZUNA_PROFILE`) cannot be stored in a preset. The box should say so where
  they are typed, as the profile editor does.
- It must fit 80 columns, and say what it drops when narrower.

## Ask

Draw the box at 140 and at 80 columns, on the board's dark theme, for a
profile with two provider presets (one of them hidden), one provider preset
the profile replaces, and one preset of its own. Also draw the add flow, with
the scope choice and the warning that names the other profiles a provider
preset reaches.

Before you finish, render every page and board you drew, at each width and
theme the brief asks for, and look at the result. Fix anything cut off,
overlapping, empty or unreadable, then render it again. Don't call a board done
from its markup alone.

When the design is done, append ` [finished]` to the artifact's title and end
the page with this line on its own:

Status: finished
