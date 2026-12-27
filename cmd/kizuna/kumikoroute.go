package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// One computer, several Kumikos: the agents under one folder belong to one
// workspace, and those under another to another. A route is one `kizuna kumiko`
// service: which Kumiko it talks to, and which agents are its own. Each route
// keeps its own place in that Kumiko's answers, its own record of what it told,
// and its own computer id there, so two never read or move each other's.
//
// The unnamed route is the one there was before routes, and keeps its unit name
// and its files as they were. doc/kumiko.md, "One computer, several Kumikos", is
// the account (Kumiko's c212).

// kumikoRouteName names a route in a unit's name and in file names.
var kumikoRouteName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// kumikoFolderText is a folder that can be written into a systemd unit, inside
// quotes: no quote, backslash, dollar sign or control character.
var kumikoFolderText = regexp.MustCompile(`^[^"\\$[:cntrl:]]+$`)

type kumikoRoute struct {
	// name is empty for the route there was before routes.
	name string
	// base is the Kumiko it talks to, as kumikoBase writes it.
	base string
	// folders are as given, made absolute; roots adds where each one leads
	// through a link. No folders is every agent.
	folders []string
	roots   []string
}

// newKumikoRoute checks a name and folders before anything is named after them.
func newKumikoRoute(name, address string, folders []string) (kumikoRoute, error) {
	if name != "" && !kumikoRouteName.MatchString(name) {
		return kumikoRoute{}, fmt.Errorf("%q cannot name a service: use up to 32 lower-case letters, digits and dashes", name)
	}
	route := kumikoRoute{name: name}
	if address != "" {
		base, err := kumikoBase(address)
		if err != nil {
			return kumikoRoute{}, err
		}
		route.base = base
	}
	for _, raw := range folders {
		folder, err := filepath.Abs(expandHome(raw))
		if err != nil {
			return kumikoRoute{}, err
		}
		if !kumikoFolderText.MatchString(folder) {
			return kumikoRoute{}, fmt.Errorf("%q cannot be a --folder: no quotes, backslashes or dollar signs", raw)
		}
		route.folders = append(route.folders, folder)
		route.roots = append(route.roots, folder)
		if real, err := filepath.EvalSymlinks(folder); err == nil && real != folder {
			route.roots = append(route.roots, real)
		}
	}
	return route, nil
}

func (r kumikoRoute) suffix() string {
	if r.name == "" {
		return ""
	}
	return "-" + r.name
}

// unit is the systemd service's name, without ".service".
func (r kumikoRoute) unit() string { return kumikoUnit + r.suffix() }

// stateFile holds the route's place in its Kumiko's answers, and what it told.
// The unnamed route's is also where every route's asks are (kumikoStateFile).
func (r kumikoRoute) stateFile() string {
	if r.name == "" {
		return kumikoStateFile
	}
	return "kumiko-" + r.name + ".json"
}

func (r kumikoRoute) computerFile() string {
	if r.name == "" {
		return kumikoComputerFile
	}
	return "kumiko-computer-" + r.name + ".json"
}

func (r kumikoRoute) roundLock() string {
	if r.name == "" {
		return kumikoRoundLockFile
	}
	return ".kumiko-" + r.name + "-round.lock"
}

// claims reports whether an ask is this route's to look up and deliver: it was
// posted to this route's Kumiko. One that says nowhere was written by an older
// kizuna, or through a server whose address the hook could not read, and is the
// unnamed route's, as every ask was before routes.
func (r kumikoRoute) claims(ask kumikoAsk) bool {
	if ask.Kumiko == "" {
		return r.name == ""
	}
	return strings.EqualFold(ask.Kumiko, r.base)
}

// workingFolder is where an agent works now, which is what a person means by
// "the agents in ~/projects", and what its repository and branch describe. The
// folder it was launched from stands in when that is not known.
func workingFolder(p peer) string {
	if p.Folder != "" {
		return p.Folder
	}
	return p.LaunchFolder
}

// insideFolder reports whether path is root or below it, by whole components:
// ~/personalx is not inside ~/personal.
func insideFolder(root, path string) bool {
	if path == "" || !filepath.IsAbs(path) {
		return false
	}
	rel, err := filepath.Rel(root, filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// covers reports whether an agent is this route's to show, and to tell.
func (r kumikoRoute) covers(p peer) bool {
	if len(r.roots) == 0 {
		return true
	}
	folder := workingFolder(p)
	for _, root := range r.roots {
		if insideFolder(root, folder) {
			return true
		}
	}
	return false
}

// scope is the agents this route covers.
func (r kumikoRoute) scope(peers []peer) []peer {
	if len(r.roots) == 0 {
		return peers
	}
	var own []peer
	for _, p := range peers {
		if r.covers(p) {
			own = append(own, p)
		}
	}
	return own
}

// --- its state -------------------------------------------------------------------

// routeFiles is the asks file and the route's own, as they are on disk.
type routeFiles struct {
	shared kumikoState
	own    kumikoState
}

func readKumikoFile(dir, name string) (kumikoState, error) {
	state := kumikoState{Asks: map[string]kumikoAsk{}}
	data, err := os.ReadFile(filepath.Join(dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return state, fmt.Errorf("read %s: %w", name, err)
	}
	if state.Asks == nil {
		state.Asks = map[string]kumikoAsk{}
	}
	return state, nil
}

func (r kumikoRoute) readFiles(dir string) (routeFiles, error) {
	shared, err := readKumikoFile(dir, kumikoStateFile)
	if err != nil {
		return routeFiles{}, err
	}
	own := shared
	if r.name != "" {
		if own, err = readKumikoFile(dir, r.stateFile()); err != nil {
			return routeFiles{}, err
		}
	}
	return routeFiles{shared: shared, own: own}, nil
}

// view is what the route may see: its own place and record, and its own asks.
func (r kumikoRoute) view(files routeFiles) kumikoState {
	view := kumikoState{Cursor: files.own.Cursor, Told: files.own.Told, Asks: map[string]kumikoAsk{}}
	for id, ask := range files.shared.Asks {
		if r.claims(ask) {
			view.Asks[id] = ask
		}
	}
	return view
}

// readRouteState is the route's view of the state, read without the lock.
func readRouteState(r kumikoRoute) (kumikoState, error) {
	dir, err := kumikoDir()
	if err != nil {
		return kumikoState{Asks: map[string]kumikoAsk{}}, err
	}
	files, err := r.readFiles(dir)
	if err != nil {
		return kumikoState{Asks: map[string]kumikoAsk{}}, err
	}
	return r.view(files), nil
}

// updateRouteState changes the route's view under the lock every writer takes,
// the hook's included, and puts it back. An ask the route does not claim is
// never handed to change, and is written back exactly as it was.
func updateRouteState(r kumikoRoute, change func(*kumikoState)) error {
	return withKumikoLock(kumikoLockFile, true, func(dir string) error {
		files, err := r.readFiles(dir)
		if err != nil {
			return err
		}
		view := r.view(files)
		change(&view)
		shared := files.shared
		for id, ask := range shared.Asks {
			if r.claims(ask) {
				delete(shared.Asks, id)
			}
		}
		for id, ask := range view.Asks {
			if _, theirs := shared.Asks[id]; !theirs {
				shared.Asks[id] = ask
			}
		}
		if r.name == "" {
			shared.Cursor, shared.Told = view.Cursor, view.Told
			return writeKumikoFile(dir, kumikoStateFile, shared)
		}
		if err := writeKumikoFile(dir, kumikoStateFile, shared); err != nil {
			return err
		}
		// A named route's own file holds no asks: they are all in one place,
		// where the hook writes them.
		return writeKumikoFile(dir, r.stateFile(), struct {
			Cursor string                `json:"cursor,omitempty"`
			Told   map[string]kumikoTold `json:"told,omitempty"`
		}{view.Cursor, view.Told})
	})
}

func writeKumikoFile(dir, name string, state any) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if before, err := os.ReadFile(filepath.Join(dir, name)); err == nil && string(before) == string(data) {
		return nil
	}
	return writeFileAtomic(filepath.Join(dir, name), data)
}

// --- which Kumiko an ask went to ----------------------------------------------

// kumikoToolServer is the MCP server a tool name says it belongs to:
// "kumiko-acme" in "mcp__kumiko-acme__postAgentRequests".
func kumikoToolServer(tool string) string {
	rest, ok := strings.CutPrefix(tool, "mcp__")
	if !ok {
		return ""
	}
	if at := strings.LastIndex(rest, "__"); at > 0 {
		return rest[:at]
	}
	return ""
}

// mcpToolServerName is a configured server's name as Claude Code puts it into
// its tool names, where only letters, digits, _ and - are kept.
var mcpToolServerChars = regexp.MustCompile(`[^A-Za-z0-9_-]`)

func mcpToolServerName(name string) string {
	return mcpToolServerChars.ReplaceAllString(name, "_")
}

// claudeMCPScopes is what Claude Code's own files say about MCP servers.
type claudeMCPScopes struct {
	Servers  map[string]claudeMCPEntry `json:"mcpServers"`
	Projects map[string]struct {
		Servers map[string]claudeMCPEntry `json:"mcpServers"`
	} `json:"projects"`
}

// mcpServerKumiko is the Kumiko an MCP server of this Claude session talks to,
// read where Claude Code reads it, in its order: the folder's own servers in its
// config, the project's .mcp.json, then the user's. Nothing when the server is
// not there (a claude.ai connector, a plugin's) or has no address: then the ask
// is the unnamed service's. It runs inside a tool call's hook, so every failure
// is silence.
func mcpServerKumiko(server, cwd string) string {
	if server == "" {
		return ""
	}
	configDir := os.Getenv("CLAUDE_CONFIG_DIR")
	if configDir == "" {
		configDir, _ = os.UserHomeDir()
	}
	var config claudeMCPScopes
	if data, err := os.ReadFile(filepath.Join(configDir, ".claude.json")); err == nil {
		_ = json.Unmarshal(data, &config)
	}
	var folders []string
	if filepath.IsAbs(cwd) {
		for dir := filepath.Clean(cwd); ; dir = filepath.Dir(dir) {
			folders = append(folders, dir)
			if dir == filepath.Dir(dir) {
				break
			}
		}
	}
	scopes := []map[string]claudeMCPEntry{}
	for _, dir := range folders {
		if project, ok := config.Projects[dir]; ok && project.Servers != nil {
			scopes = append(scopes, project.Servers)
			break
		}
	}
	for _, dir := range folders {
		var project claudeMCPScopes
		if data, err := os.ReadFile(filepath.Join(dir, ".mcp.json")); err == nil && json.Unmarshal(data, &project) == nil {
			scopes = append(scopes, project.Servers)
			break
		}
	}
	scopes = append(scopes, config.Servers)
	for _, servers := range scopes {
		for name, entry := range servers {
			if mcpToolServerName(name) != server {
				continue
			}
			if entry.URL == "" {
				// A server run as a command says nothing of where it goes.
				return ""
			}
			return kumikoAddressOf(entry.URL)
		}
	}
	return ""
}

// kumikoAddressOf is where a server's address points, written as kumikoBase
// writes it. One kumikoBase refuses is still written down, so that no service
// takes it for its own: none can be installed with it.
func kumikoAddressOf(raw string) string {
	if base, err := kumikoBase(raw); err == nil {
		return base
	}
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Scheme + "://" + u.Host
	}
	return "unknown"
}
