package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// What the user writes to a session in Kumiko, on a phone or at another desk.
// This tells the session there is something to read, and the session reads it
// from Kumiko itself.
//
// The words never pass through here. An inbox is a folder any process of the
// user's can write to, and an agent acts on what its user says: a notice that
// carried the words would be a way to speak for them. So the notice names the
// message, Kumiko gives it out, and only somebody signed in there can write one.

const (
	// messageWritten marks that notice, as messageAnswer marks an answer's.
	messageWritten = "written"
	// kumikoTellAgain is how long an idle session has to read what it was told
	// about before it is told once more, and kumikoTellMost how often it is told.
	// One that is working gets there on its own.
	kumikoTellAgain = 10 * time.Minute
	kumikoTellMost  = 3
)

var kumikoMessageID = regexp.MustCompile(`^am_[0-9a-f]{20}$`)

// kumikoTold is a message a session here was told about and has not read.
type kumikoTold struct {
	At    time.Time `json:"at"`
	Times int       `json:"times"`
}

// kumikoWritten is a message nobody has read, by the key its session was shared
// under. Kumiko does not send the words either.
type kumikoWritten struct {
	ID      string `json:"id"`
	Session string `json:"session"`
}

// written reads what waits for the sessions of this computer.
func (s *liveSharer) written(ctx context.Context) ([]kumikoWritten, error) {
	var reply struct {
		Messages []kumikoWritten `json:"messages"`
	}
	err := s.client.get(ctx, "/api/agent/computers/"+url.PathEscape(s.computer)+"/messages", nil, &reply)
	var refused kumikoStatusError
	if errors.As(err, &refused) && refused.status == http.StatusNotFound {
		// A Kumiko in which nobody can write to a session yet.
		return nil, nil
	}
	return slices.DeleteFunc(reply.Messages, func(m kumikoWritten) bool {
		// The id goes into a line an agent reads and acts on.
		return !kumikoMessageID.MatchString(m.ID)
	}), err
}

func liveKey(p peer) string {
	if p.Session != "" {
		return p.Session
	}
	return p.ID
}

// tellWritten leaves each session a notice about the messages it was not told
// about, one notice however many there are.
func (s *liveSharer) tellWritten(ctx context.Context, peers []peer, stdout io.Writer) error {
	waiting, err := s.written(ctx)
	if err != nil {
		return err
	}
	state, err := readRouteState(s.route)
	if err != nil {
		return err
	}
	if len(waiting) == 0 && len(state.Told) == 0 {
		return nil
	}
	now := s.probe.now()
	told := map[string]kumikoTold{}
	due := map[string][]string{}
	for _, m := range waiting {
		before, known := state.Told[m.ID]
		if known {
			told[m.ID] = before
		}
		if !known || before.Times < kumikoTellMost && now.Sub(before.At) >= kumikoTellAgain {
			due[m.Session] = append(due[m.Session], m.ID)
		}
	}
	// Kumiko knows a session by its key as it was sent, home and name rewritten.
	sentAs := currentRedactor().text
	for _, p := range peers {
		// A notice it has not opened yet is not said again.
		opened := !slices.ContainsFunc(inboxMessages(p.lockDir), func(m message) bool { return m.Kind == messageWritten })
		var tell []string
		for _, id := range due[sentAs(liveKey(p))] {
			if told[id].Times == 0 || p.State == "idle" && opened {
				tell = append(tell, id)
			}
		}
		if len(tell) == 0 {
			continue
		}
		result, err := leaveMessage(p, message{From: kumikoSender, Kind: messageWritten, Sent: now, Text: writtenNotice(tell)}, "auto")
		if err != nil {
			fmt.Fprintf(stdout, "%s: %v\n", strings.Join(tell, ", "), err)
			continue
		}
		fmt.Fprintf(stdout, "%s: %s\n", strings.Join(tell, ", "), result.Summary)
		for _, id := range tell {
			told[id] = kumikoTold{At: now, Times: told[id].Times + 1}
		}
	}
	// Told, then written down: a round that dies in between tells it twice, and
	// reading a message twice gives the same words.
	return updateRouteState(s.route, func(current *kumikoState) { current.Told = told })
}

func writtenNotice(ids []string) string {
	if len(ids) == 1 {
		return fmt.Sprintf("Written: %s.\nRead it with postAgentMessagesByIdRead, id %s.", ids[0], ids[0])
	}
	return fmt.Sprintf("Written, oldest first: %s.\nRead each of them with postAgentMessagesByIdRead before you act on one.", strings.Join(ids, ", "))
}
