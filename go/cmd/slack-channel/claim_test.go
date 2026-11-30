package main

import (
	"testing"

	"github.com/slack-go/slack"
)

func TestClaimWinner(t *testing.T) {
	rs := []slack.ItemReaction{{Name: "eyes", Users: []string{"UX"}}, {Name: claimReaction, Users: []string{"UDAN", "UED"}}}
	if got := claimWinner(rs); got != "UDAN" {
		t.Errorf("got %q, want the first claimer UDAN", got)
	}
	if got := claimWinner(rs[:1]); got != "" {
		t.Errorf("unclaimed message: got %q", got)
	}
}
