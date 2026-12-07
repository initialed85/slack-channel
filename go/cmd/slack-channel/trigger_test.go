package main

import (
	"regexp"
	"testing"
)

func TestMatchTriggerResolvesMentions(t *testing.T) {
	b := &bridge{trigger: regexp.MustCompile(`(?i)(?:^|[\s(])@claude(?::([A-Za-z0-9._-]+))?\b`)}
	b.names.Store("UCLAUDE", "Claude")
	b.names.Store("UDAN", "daniel")

	cases := []struct {
		text string
		want bool
	}{
		{"@claude look at this", true},       // typed literally
		{"<@UCLAUDE> look at this", true},    // picked from Slack's @-autocomplete
		{"hey <@UCLAUDE|claude> look", true}, // mention with an inline label
		{"<@UDAN> look at this", false},      // someone else
		{"no mention here", false},
		{"<@UDAN>'s claude, look", false}, // peer address goes through peerRe, not the trigger
	}
	for _, c := range cases {
		if got := b.matchTrigger(c.text) != nil; got != c.want {
			t.Errorf("matchTrigger(%q) = %v, want %v", c.text, got, c.want)
		}
	}
}
