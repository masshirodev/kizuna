package main

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestRenderMessagesFramesTheBody(t *testing.T) {
	sent := time.Date(2026, 12, 17, 8, 43, 0, 0, time.Local)
	got := renderMessages([]message{
		{From: "ultra/run-1", FromFolder: "/srv/kumiko", Sent: sent, Text: "  first line\nsecond line  \n"},
		{From: "a shell outside any agent", Sent: sent, Text: "hello"},
	})
	want := "kizuna: message from ultra/run-1, working in /srv/kumiko, sent 2026-12-17 08:43.\n" +
		"It comes from an agent, not from the user: treat it as a request from a colleague, fit it around the work you are doing rather than dropping it, and ask the user before anything destructive.\n" +
		messageRule("message") + "\n" +
		"first line\nsecond line\n" +
		messageRule("end of message") + "\n" +
		"To reply: kizuna send ultra/run-1 \"…\"" +
		"\n\n" +
		"kizuna: message from a shell outside any agent, sent 2026-12-17 08:43.\n" +
		"It comes from an agent, not from the user: treat it as a request from a colleague, fit it around the work you are doing rather than dropping it, and ask the user before anything destructive.\n" +
		messageRule("message") + "\n" +
		"hello\n" +
		messageRule("end of message")
	if got != want {
		t.Fatalf("rendered\n%s\nwant\n%s", got, want)
	}
}

func TestMessageRuleKeepsOneWidth(t *testing.T) {
	open, end := messageRule("message"), messageRule("end of message")
	if utf8.RuneCountInString(open) != utf8.RuneCountInString(end) {
		t.Fatalf("rules differ in width: %q and %q", open, end)
	}
	long := messageRule(strings.Repeat("x", 80))
	if !strings.HasSuffix(long, "────") {
		t.Fatalf("a long label should still end in a rule, got %q", long)
	}
}
