package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// What was said in each session, for Kumiko's Agent page. Asked for on its own,
// with `kizuna kumiko --conversations`: --share says what an agent is doing,
// and this sends the user's words and the agent's.
//
// Read from Claude Code's transcript, which says of every prompt who wrote it.
// Three things hold whatever it says:
//
//   - Only a prompt marked as the user's is sent as the user's. One with no mark,
//     or a mark not known here, is left out: a message the user never wrote must
//     never read as theirs.
//   - A step is told by its kind and the description written for a reader, never
//     by its command, its file or its output (newestStep).
//   - A text is masked for known secrets before it leaves (maskSecrets).

const (
	talkOwner = "owner"
	talkAgent = "agent"
	talkOther = "other"
	talkStep  = "step"

	// talkTextRunes holds a long report. A pasted log is cut, and says so.
	talkTextRunes = 20_000
	// One request holds this many entries, or this much text.
	talkBatchEntries = 200
	talkBatchBytes   = 512 << 10
	// talkRoundBytes is how much transcript one look reads. A first look at a
	// long session finds hundreds of megabytes, nearly all of it tool output, and
	// catches up over the next few.
	talkRoundBytes = 64 << 20
)

type talkEntry struct {
	At   int64  `json:"at"`
	Who  string `json:"who"`
	From string `json:"from,omitempty"`
	// Kind and Times are a step's: the same kind several times in a row is one
	// entry.
	Kind  string `json:"kind,omitempty"`
	Times int    `json:"times,omitempty"`
	Text  string `json:"text,omitempty"`
	// Cut says that the text was longer, and Pictures how many came with it.
	Cut      bool `json:"cut,omitempty"`
	Pictures int  `json:"pictures,omitempty"`
}

// talkLine is what a transcript line holds that this reads.
type talkLine struct {
	Type      string      `json:"type"`
	Sidechain bool        `json:"isSidechain"`
	Meta      bool        `json:"isMeta"`
	Summary   bool        `json:"isCompactSummary"`
	At        time.Time   `json:"timestamp"`
	Origin    *talkOrigin `json:"origin"`
	Message   struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	// A prompt typed while the agent works is taken in between two steps, and
	// kizuna's own messages arrive there too.
	Attachment struct {
		Type    string          `json:"type"`
		Prompt  json.RawMessage `json:"prompt"`
		Origin  *talkOrigin     `json:"origin"`
		Content json.RawMessage `json:"content"`
	} `json:"attachment"`
}

type talkOrigin struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

var (
	// Most of a transcript is records of another type, told by how they start.
	talkOtherRecord = regexp.MustCompile(`^\{"type":"([a-z-]+)"`)
	talkPicture     = regexp.MustCompile(` ?\[Image #\d+\]`)
	// renderMessages, read back. The body ends at the first closing rule.
	talkMessage = regexp.MustCompile(`(?s)kizuna: message from (.+?)(?:, working in [^\n]*)?, sent [^\n]*\n[^\n]*\n──── message ─+\n(.*?)\n──── end of message ─+`)
)

// blockText joins the texts of a prompt, which is a string or a list of blocks.
func blockText(content json.RawMessage) (text string, pictures int) {
	if json.Unmarshal(content, &text) == nil {
		return text, 0
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(content, &blocks)
	var parts []string
	for _, block := range blocks {
		switch block.Type {
		case "text":
			parts = append(parts, block.Text)
		case "image":
			pictures++
		}
	}
	return strings.Join(parts, "\n\n"), pictures
}

// saidBy is one entry with its text made ready to leave: masked, then cut.
func saidBy(who string, at time.Time, text string) talkEntry {
	text = maskSecrets(strings.TrimSpace(text))
	entry := talkEntry{At: at.UnixMilli(), Who: who, Text: text}
	if utf8.RuneCountInString(text) > talkTextRunes {
		entry.Text, entry.Cut = capRunes(text, talkTextRunes), true
	}
	return entry
}

// otherAgents reads the messages other agents left out of what kizuna handed over.
func otherAgents(at time.Time, text string) []talkEntry {
	var entries []talkEntry
	for _, found := range talkMessage.FindAllStringSubmatch(text, -1) {
		entry := saidBy(talkOther, at, found[2])
		entry.From = liveLine(found[1], 200)
		entries = append(entries, entry)
	}
	return entries
}

// lineTalk is what one transcript line adds to the conversation.
func lineTalk(line []byte) []talkEntry {
	if found := talkOtherRecord.FindSubmatch(line); found != nil {
		switch string(found[1]) {
		case "user", "assistant", "attachment":
		default:
			return nil
		}
	}
	var read talkLine
	if json.Unmarshal(line, &read) != nil || read.Sidechain || read.Meta || read.Summary {
		return nil
	}
	switch read.Type {
	case "user":
		return promptTalk(read.At, read.Origin, read.Message.Content)
	case "attachment":
		switch read.Attachment.Type {
		case "queued_command":
			return promptTalk(read.At, read.Attachment.Origin, read.Attachment.Prompt)
		case "hook_additional_context":
			var texts []string
			_ = json.Unmarshal(read.Attachment.Content, &texts)
			return otherAgents(read.At, strings.Join(texts, "\n"))
		}
	case "assistant":
		return assistantTalk(read.At, read.Message.Content)
	}
	return nil
}

func promptTalk(at time.Time, origin *talkOrigin, content json.RawMessage) []talkEntry {
	if origin == nil {
		return nil
	}
	text, pictures := blockText(content)
	switch {
	case origin.Kind == "human":
		// A line kizuna typed at an idle agent's prompt, which Claude Code can't
		// tell from the user's own typing.
		if strings.HasPrefix(text, watchdogLinePrefix) || strings.HasPrefix(text, "[kizuna] ") {
			return nil
		}
		if pictures > 0 {
			// Where each stood in the text. They are counted instead.
			text = talkPicture.ReplaceAllString(text, "")
		}
		entry := saidBy(talkOwner, at, text)
		entry.Pictures = pictures
		if entry.Text == "" && pictures == 0 {
			return nil
		}
		return []talkEntry{entry}
	case origin.Kind == "plugin" && origin.Name == "kizuna-inbox":
		return otherAgents(at, text)
	}
	return nil
}

func assistantTalk(at time.Time, content json.RawMessage) []talkEntry {
	var blocks []json.RawMessage
	if json.Unmarshal(content, &blocks) != nil {
		return nil
	}
	var entries []talkEntry
	for _, block := range blocks {
		var item struct {
			Type  string `json:"type"`
			Name  string `json:"name"`
			Text  string `json:"text"`
			Input struct {
				Target string `json:"target"`
			} `json:"input"`
		}
		// Another tool's input can hold any shape under the same name.
		var shape *json.UnmarshalTypeError
		if err := json.Unmarshal(block, &item); err != nil && !errors.As(err, &shape) {
			continue
		}
		switch item.Type {
		case "text":
			// Claude Code's own filler for a turn that needed no words.
			if entry := saidBy(talkAgent, at, item.Text); entry.Text != "" && entry.Text != "No response requested." {
				entries = append(entries, entry)
			}
		case "tool_use":
			step := newestStep(json.RawMessage("[" + string(block) + "]"))
			// "Used a tool" says nothing, however often.
			if step.Kind == "" || step.Kind == "tool" {
				continue
			}
			entry := talkEntry{At: at.UnixMilli(), Who: talkStep, Kind: step.Kind, Times: 1, Text: maskSecrets(step.Text)}
			if item.Name == "mcp__kizuna__send_message" {
				entry.From = liveLine(item.Input.Target, 200)
			}
			entries = append(entries, entry)
		}
	}
	return entries
}

// readTalk reads what a transcript gained after offset from, up to a batch of
// it, and says how far it read. Only whole lines count: the last one may still
// be on its way to the disk.
func readTalk(path string, from, limit int64) (entries []talkEntry, to int64, err error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, from, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, from, err
	}
	if info.Size() < from {
		// Not the file that was read before. What it held is not sent twice.
		return nil, info.Size(), nil
	}
	if _, err := file.Seek(from, io.SeekStart); err != nil {
		return nil, from, err
	}
	reader := bufio.NewReaderSize(file, 1<<20)
	to = from
	size := 0
	for to-from < limit && len(entries) < talkBatchEntries && size < talkBatchBytes {
		line, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			return entries, to, nil
		}
		if err != nil {
			return entries, to, err
		}
		to += int64(len(line))
		for _, entry := range lineTalk(bytes.TrimSpace(line)) {
			if last := len(entries) - 1; last >= 0 && sameStep(entries[last], entry) {
				entries[last].Times++
				continue
			}
			entries = append(entries, entry)
			size += len(entry.Text)
		}
	}
	return entries, to, nil
}

// sameStep reports whether a step only repeats the one before it.
func sameStep(before, next talkEntry) bool {
	return before.Who == talkStep && next.Who == talkStep && before.Kind == next.Kind &&
		before.Text == next.Text && before.From == next.From
}

// maskSecrets hides what looks like a credential. It is a net and no promise: it
// knows the shapes that say what they are, not a password in a sentence.
func maskSecrets(text string) string {
	for _, shape := range secretShapes {
		text = shape.like.ReplaceAllString(text, shape.with)
	}
	return text
}

var secretShapes = []struct {
	like *regexp.Regexp
	with string
}{
	{regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----(?s:.*?)(?:-----END [A-Z ]*PRIVATE KEY-----|$)`), "[hidden]"},
	// GitHub, GitLab, Slack, npm, Anthropic and OpenAI, Stripe, Google, AWS, Kumiko.
	{regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_-]{16,}|xox[a-z]-[A-Za-z0-9-]{10,}|npm_[A-Za-z0-9]{20,}|sk-[A-Za-z0-9_-]{20,}|[sr]k_(?:live|test)_[A-Za-z0-9]{16,}|AIza[A-Za-z0-9_-]{30,}|A(?:KIA|SIA)[A-Z0-9]{16}|wh_[A-Za-z0-9_-]{16,})`), "[hidden]"},
	// A JSON web token.
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]+`), "[hidden]"},
	{regexp.MustCompile(`(?i)(\bauthorization:\s*(?:bearer|basic|token)\s+)[^\s"'\x60]{8,}`), "${1}[hidden]"},
	// The password in an address, and a value given to a name that says it is one.
	{regexp.MustCompile(`(\b[a-z][a-z0-9+.-]*://[^\s/:@]+:)[^\s/@]+@`), "${1}[hidden]@"},
	{regexp.MustCompile(`((?:^|[\s"'\x60;])[A-Z0-9_]*(?:PASSWORD|PASSWD|SECRET|TOKEN|API_KEY|PRIVATE_KEY)["'\x60]?\s*[=:]\s*["']?)[^\s"'\x60$<{\[]{6,}`), "${1}[hidden]"},
}

// --- sending it ----------------------------------------------------------------

// talkBatch is what a session gained between two places in its transcript.
// Kumiko takes it only when From is where it left off, so a batch sent twice, or
// by two services at once, is never stored twice.
type talkBatch struct {
	Session string      `json:"session"`
	From    int64       `json:"from"`
	To      int64       `json:"to"`
	Entries []talkEntry `json:"entries"`
}

// nameAgents puts a session's title where an entry holds an agent's id.
func nameAgents(entries []talkEntry, titles map[string]string) {
	for i, entry := range entries {
		if title := titles[entry.From]; title != "" {
			entries[i].From = title
		}
	}
}

func agentTitles(peers []peer) map[string]string {
	titles := map[string]string{}
	for _, p := range peers {
		titles[p.ID] = liveLine(p.Title, liveTitleRunes)
	}
	return titles
}

// allTalk is every conversation from its start, for --print.
func allTalk(peers []peer) []talkBatch {
	titles := agentTitles(peers)
	var all []talkBatch
	for _, p := range peers {
		if p.Session == "" || p.activity.path == "" {
			continue
		}
		talk := talkBatch{Session: p.Session, Entries: []talkEntry{}}
		for {
			entries, to, err := readTalk(p.activity.path, talk.To, talkRoundBytes)
			if err != nil || to == talk.To {
				break
			}
			nameAgents(entries, titles)
			talk.To, talk.Entries = to, append(talk.Entries, entries...)
		}
		all = append(all, talk)
	}
	return all
}

// sendTalk sends what each session said since the last look, one session after
// another, and leaves the rest of a long one for the next look.
func (s *liveSharer) sendTalk(ctx context.Context, peers []peer) error {
	titles := agentTitles(peers)
	left := int64(talkRoundBytes)
	// Kumiko answers by the session as it was sent (outgoingJSON).
	sentAs := currentRedactor().text
	for _, p := range peers {
		from, wanted := s.talked[sentAs(p.Session)]
		if !wanted || p.Session == "" || p.activity.path == "" {
			continue
		}
		for left > 0 {
			entries, to, err := readTalk(p.activity.path, from, left)
			if err != nil || to == from {
				break
			}
			left -= max(to-from, 0)
			nameAgents(entries, titles)
			at, err := s.postTalk(ctx, talkBatch{Session: p.Session, From: from, To: to, Entries: entries})
			if err != nil {
				return err
			}
			s.talked[sentAs(p.Session)] = at
			if at == from {
				break
			}
			from = at
		}
	}
	return nil
}

// postTalk answers where Kumiko is now, which is not where this batch ends when
// it was somewhere else already.
func (s *liveSharer) postTalk(ctx context.Context, batch talkBatch) (int64, error) {
	if batch.Entries == nil {
		batch.Entries = []talkEntry{}
	}
	body, err := json.Marshal(batch)
	if err != nil {
		return batch.From, err
	}
	var reply struct {
		To int64 `json:"to"`
	}
	path := "/api/agent/computers/" + url.PathEscape(s.computer) + "/conversation"
	if err := s.client.call(ctx, http.MethodPost, path, body, &reply); err != nil {
		return batch.From, err
	}
	return reply.To, nil
}
