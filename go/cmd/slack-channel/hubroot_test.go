package main

import (
	"regexp"
	"testing"
	"time"
)

func TestAgentRootMentionGrant(t *testing.T) {
	pi := &agent{kind: "pi", trigger: regexp.MustCompile(`(?:^|\s)@pi\b`)}
	codex := &agent{kind: "codex", trigger: regexp.MustCompile(`(?:^|\s)@codex\b`)}
	b := &bridge{agents: []*agent{pi, codex}, agentHops: 64, hops: newHopLog(),
		agentRootChannels: map[string]bool{"C0TESTCH1": true, "C0TESTCH2": true}}
	h := &hub{b: b, grants: map[string]map[string]time.Time{}}
	h.grant("pi", "C0TESTCH1", "1.2")
	h.grant("pi", "C0TESTCH3", "1.2")
	for _, tc := range []struct {
		tool, ch, thread, text string
		want                   bool
	}{
		{"say", "C0TESTCH1", "", "@codex check", true},
		{"say", "C0TESTCH1", "", "@pi check", false},
		{"say", "C0TESTCH1", "", "mention @codex", false},
		{"say", "C0TESTCH1", "9.9", "@codex check", false},
		{"say", "C0TESTCH1", "1.2", "regular reply", true},
		{"upload", "C0TESTCH1", "", "@codex check", false},
		{"say", "C0TESTCH2", "", "@codex check", false},
		{"say", "C0TESTCH3", "", "@codex check", false},
	} {
		args := map[string]any{"thread_ts": tc.thread, "text": tc.text}
		if got := h.canWrite(pi, tc.tool, tc.ch, args); got != tc.want {
			t.Errorf("%+v: got %t", tc, got)
		}
	}
	h.grants["pi"]["C0TESTCH1/1.2"] = time.Now().Add(-grantTTL - time.Minute)
	if h.rootMentionAllowed(pi, "C0TESTCH1", "@codex check") {
		t.Fatal("an expired grant must not authorize a root post")
	}
}

func TestAgentRootMentionBudget(t *testing.T) {
	h := newHopLog()
	key := rootMentionKey("C0TESTCH1")
	for range rootMentionLimit {
		if !h.take(key, "", rootMentionLimit) {
			t.Fatal("budget exhausted too early")
		}
	}
	if h.take(key, "", rootMentionLimit) {
		t.Fatal("root posts must have a bounded budget")
	}
	h.human(key, "continue", rootMentionLimit)
	if !h.take(key, "", rootMentionLimit) {
		t.Fatal("owner message should reset the budget")
	}
}
