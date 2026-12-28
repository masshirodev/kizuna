package main

import (
	"bytes"
	"encoding/json"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
)

// Who the user is never leaves the machine with what kizuna shares. Agents write
// absolute paths in their prose, and a home folder is usually named after the
// person: /home/<first>.<last>. So everything sent to Kumiko, and everything
// --print writes, passes through outgoingJSON, which rewrites the home folder as
// ~ and the login name as [user] in every string it holds, keys included.
//
// It works on the JSON that is about to leave, not on the fields that make it:
// a field added later passes through it without anybody having to remember to
// call it. doc/kumiko.md, "Who you are", is the account (Kumiko's c211).

// redactUser is what stands for the login name standing alone as a word.
const redactUser = "[user]"

// genericLogins are login names that name nobody, so rewriting them would only
// spoil the prose (a CI runner's "runner", a container's "root").
var genericLogins = map[string]bool{
	"root": true, "user": true, "admin": true, "runner": true, "ubuntu": true,
	"debian": true, "vscode": true, "codespace": true, "node": true,
}

type redaction struct {
	like *regexp.Regexp
	with string
}

// redactor rewrites what would say who the user is.
type redactor struct {
	paths []redaction
	names []*regexp.Regexp
}

// currentRedactor is built from this process's home and login each time: it is
// a few patterns, and a test (or a service started with another HOME) gets its
// own.
func currentRedactor() redactor {
	home, _ := os.UserHomeDir()
	login := ""
	if who, err := user.Current(); err == nil {
		login = who.Username
	}
	return redactorFor(home, login)
}

// claudeProjectKey is how Claude Code names a folder's project directory: every
// character that is not a letter or a digit becomes a dash, so
// /home/first.last/personal is -home-first-last-personal.
func claudeProjectKey(path string) string {
	return notAlphanumeric.ReplaceAllString(path, "-")
}

var notAlphanumeric = regexp.MustCompile(`[^A-Za-z0-9]`)

func redactorFor(home, login string) redactor {
	var r redactor
	homes := []string{}
	if home = filepath.Clean(home); filepath.IsAbs(home) && home != "/" {
		homes = append(homes, home)
		if real, err := filepath.EvalSymlinks(home); err == nil && real != home && real != "/" {
			homes = append(homes, real)
		}
	}
	// The longer first, so a home inside another's path is not cut in half.
	if len(homes) == 2 && len(homes[1]) > len(homes[0]) {
		homes[0], homes[1] = homes[1], homes[0]
	}
	for _, h := range homes {
		// Only the whole folder: /home/ana is not inside /home/anabel, nor is
		// /home/ana.old, but a full stop may end the sentence it is in.
		r.paths = append(r.paths, redaction{regexp.MustCompile(regexp.QuoteMeta(h) + `([^A-Za-z0-9._-]|\.[^A-Za-z0-9]|\.?$)`), "~${1}"})
		// The same folder inside a link, where each slash is %2F.
		r.paths = append(r.paths, redaction{regexp.MustCompile(`(?i)` + regexp.QuoteMeta(url.PathEscape(h)) + `([^A-Za-z0-9._-]|$)`), "~${1}"})
	}
	for _, h := range homes {
		r.paths = append(r.paths, redaction{regexp.MustCompile(regexp.QuoteMeta(claudeProjectKey(h)) + `([^A-Za-z0-9]|$)`), "~${1}"})
	}
	if login == "" || genericLogins[strings.ToLower(login)] || len([]rune(login)) < 2 {
		return r
	}
	words := []string{login}
	parts := strings.FieldsFunc(login, func(c rune) bool { return c == '.' || c == '_' || c == '-' })
	if len(parts) > 1 {
		for _, part := range parts {
			// A part of two letters is in too many words to take out of them all.
			if len([]rune(part)) >= 3 && !genericLogins[strings.ToLower(part)] {
				words = append(words, part)
			}
		}
	}
	for _, word := range words {
		// A word is bounded by anything that is not a letter or a digit, an
		// underscore included: ana_lima_notes names ana as much as "ana" does.
		// So is a character a link has escaped, whose code ends in one: %2Fana.
		r.names = append(r.names, regexp.MustCompile(`(?i)(^|[^\pL\pN]|%[0-9A-F]{2})`+regexp.QuoteMeta(word)+`([^\pL\pN]|$)`))
	}
	return r
}

// text rewrites one string.
func (r redactor) text(s string) string {
	for _, path := range r.paths {
		s = path.like.ReplaceAllString(s, path.with)
	}
	for _, name := range r.names {
		// A match takes the character after it, which may be where the next one
		// starts ("ana ana"), so it runs until nothing changes.
		for range 8 {
			next := name.ReplaceAllString(s, "${1}"+redactUser+"${2}")
			if next == s {
				break
			}
			s = next
		}
	}
	return s
}

// value rewrites every string in a decoded JSON value.
func (r redactor) value(v any) any {
	switch v := v.(type) {
	case string:
		return r.text(v)
	case []any:
		for i := range v {
			v[i] = r.value(v[i])
		}
		return v
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[r.text(key)] = r.value(item)
		}
		return out
	}
	return v
}

// json rewrites a JSON document. Numbers are kept as they were written, since a
// transcript offset must come back exactly.
func (r redactor) json(body []byte) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var v any
	if err := decoder.Decode(&v); err != nil {
		return nil, err
	}
	return json.Marshal(r.value(v))
}

// outgoingJSON is the one way a document leaves for Kumiko or reaches --print.
func outgoingJSON(body []byte) ([]byte, error) {
	return currentRedactor().json(body)
}
