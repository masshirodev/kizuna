package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

const (
	messageOne = "am_0123456789abcdef0123"
	messageTwo = "am_fedcba9876543210fedc"
)

// tellRound runs one round and returns the notices each peer now has.
func tellRound(t *testing.T, sharer *liveSharer, peers []peer) (log string, notices [][]message) {
	t.Helper()
	var out bytes.Buffer
	if err := sharer.round(context.Background(), Config{}, &out); err != nil {
		t.Fatal(err)
	}
	for _, p := range peers {
		notices = append(notices, inboxMessages(p.lockDir))
	}
	return out.String(), notices
}

// writtenTo is two sessions and what the user wrote to them in Kumiko.
func writtenTo(t *testing.T, written ...kumikoWritten) (*takesPictures, *liveSharer, []peer, *time.Time) {
	t.Helper()
	isolatePeers(t)
	now := kumikoNow
	peers := []peer{claudePeer("run-1", "s1", "busy"), claudePeer("run-2", "s2", "busy")}
	for i := range peers {
		peers[i].lockDir, peers[i].Delivery = t.TempDir(), "mod"
	}
	kumiko := &takesPictures{written: &written}
	return kumiko, kumiko.sharer(t, &peers, &now), peers, &now
}

func TestASessionIsToldTheUserWroteToItAndNotWhat(t *testing.T) {
	kumiko, sharer, peers, _ := writtenTo(t, kumikoWritten{messageOne, "s1"}, kumikoWritten{messageTwo, "s1"},
		kumikoWritten{"am_1; rm -rf ~", "s1"}, kumikoWritten{"am_00000000000000000000", "gone"})
	log, notices := tellRound(t, sharer, peers)
	// One notice for both of its messages, and none for anybody else.
	if len(notices[0]) != 1 || len(notices[1]) != 0 {
		t.Fatalf("told %d and %d times; log %q", len(notices[0]), len(notices[1]), log)
	}
	text := renderMessages(notices[0])
	for _, want := range []string{"your user wrote to you in Kumiko", messageOne + ", " + messageTwo, "postAgentMessagesByIdRead", "read them there"} {
		if !strings.Contains(text, want) {
			t.Errorf("the notice lacks %q:\n%s", want, text)
		}
	}
	for _, never := range []string{"rm -rf", "from an agent", "kizuna send"} {
		if strings.Contains(text, never) {
			t.Errorf("the notice says %q:\n%s", never, text)
		}
	}
	if !kumiko.pictures[0].Delivers || kumiko.pictures[0].Talks {
		t.Fatalf("the picture says %+v", kumiko.pictures[0])
	}
	// Told once, also after a restart of the service.
	if _, notices = tellRound(t, sharer, peers); len(notices[0]) != 1 {
		t.Fatal("told twice")
	}
	*kumiko.written = nil
	tellRound(t, sharer, peers)
	if state, err := readKumikoState(); err != nil || len(state.Told) != 0 {
		t.Fatalf("a message that was read is still remembered: %+v (%v)", state.Told, err)
	}
}

func TestAnIdleSessionThatDidNotReadIsToldAgainAFewTimes(t *testing.T) {
	_, sharer, peers, now := writtenTo(t, kumikoWritten{messageOne, "s1"})
	told := 0
	round := func(after time.Duration, want int, why string) {
		t.Helper()
		*now = now.Add(after)
		tellRound(t, sharer, peers)
		if told += len(drainInbox(peers[0].lockDir)); told != want {
			t.Fatalf("told %d times, want %d: %s", told, want, why)
		}
	}
	round(0, 1, "the first look")
	round(kumikoTellAgain, 1, "it is working, and gets there on its own")
	peers[0].State = "idle"
	round(0, 2, "it stopped without reading it")
	round(kumikoTellAgain-time.Second, 2, "it was told a moment ago")
	round(time.Second, 3, "it still has not")
	round(24*time.Hour, 3, "saying it again will not help")
}

func TestANoticeNobodyOpenedIsNotRepeated(t *testing.T) {
	kumiko, sharer, peers, now := writtenTo(t, kumikoWritten{messageOne, "s1"})
	peers[0].State = "idle"
	tellRound(t, sharer, peers)
	*now = now.Add(kumikoTellAgain)
	if _, notices := tellRound(t, sharer, peers); len(notices[0]) != 1 {
		t.Fatalf("%d notices about one message", len(notices[0]))
	}
	// Something new is said all the same.
	*kumiko.written = append(*kumiko.written, kumikoWritten{messageTwo, "s1"})
	if _, notices := tellRound(t, sharer, peers); len(notices[0]) != 2 || !strings.Contains(notices[0][1].Text, messageTwo) {
		t.Fatalf("the second message was not told: %+v", notices[0])
	}
}

func TestAKumikoWhereNobodyCanWriteIsNoFailure(t *testing.T) {
	kumiko, sharer, peers, _ := writtenTo(t)
	kumiko.written = nil
	if log, _ := tellRound(t, sharer, peers); log != "" || kumiko.reads != 1 {
		t.Fatalf("asked %d times and said %q", kumiko.reads, log)
	}
}

func TestAnAgentWithoutAConversationIsToldByItsInstance(t *testing.T) {
	kumiko, sharer, peers, _ := writtenTo(t)
	peers[1].Provider, peers[1].Session, peers[1].Delivery = "opencode", "", "mcp"
	*kumiko.written = []kumikoWritten{{messageOne, peers[1].ID}}
	if _, notices := tellRound(t, sharer, peers); len(notices[1]) != 1 {
		t.Fatal("it was not told")
	}
}

func TestAnIdleAgentWithNoModIsToldTheUserWrote(t *testing.T) {
	nudge := nudgeText(message{From: kumikoSender, Kind: messageWritten})
	if !strings.Contains(nudge, "Your user wrote to you") || strings.Contains(nudge, "Another agent") || strings.Contains(nudge, "\n") {
		t.Fatalf("nudge = %q", nudge)
	}
}
