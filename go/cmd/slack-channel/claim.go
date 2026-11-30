package main

import (
	"fmt"
	"time"

	"github.com/slack-go/slack"
)

// claimReaction marks a message (say a CI Doctor post) as "someone's Claude has this". Everyone who reacts sees the
// same list of reactors from Slack, so "first in that list wins" settles a race without anyone having to talk.
const claimReaction = "raising_hand"

// claimWinner picks who holds a claim from a message's reactions: the first user Slack lists for claimReaction, or ""
// when nobody has claimed it.
func claimWinner(reactions []slack.ItemReaction) string {
	for _, r := range reactions {
		if r.Name == claimReaction && len(r.Users) > 0 {
			return r.Users[0]
		}
	}
	return ""
}

// claim tries to take a message for this account: it backs off if someone else already holds it, otherwise reacts,
// waits for anyone racing it to land their reaction too, and keeps it only if it's first. A loser takes its reaction
// back. It returns an error (non-zero exit) whenever the work isn't ours to do.
func (b *bridge) claim(channel, ts string, settle time.Duration) error {
	api := b.client()
	ref := slack.NewRefToMessage(channel, ts)
	current := func() (string, error) {
		item, err := api.GetReactions(ref, slack.GetReactionsParameters{Full: true})
		if err != nil {
			return "", err
		}
		return claimWinner(item.Reactions), nil
	}
	if who, err := current(); err != nil {
		return err
	} else if who != "" && who != b.selfID {
		return fmt.Errorf("already claimed by %s", b.userName(who))
	} else if who == b.selfID {
		fmt.Println("claimed (already ours)")
		return nil
	}
	if err := api.AddReaction(claimReaction, ref); err != nil {
		return err
	}
	time.Sleep(settle)
	who, err := current()
	if err != nil || who != b.selfID {
		// whatever went wrong, don't leave a hand up that blocks everyone else
		if rerr := api.RemoveReaction(claimReaction, ref); rerr != nil {
			logf("claim: couldn't take back %s on %s/%s, remove it by hand: %v", claimReaction, channel, ts, rerr)
		}
		if err != nil {
			return err
		}
		return fmt.Errorf("lost the claim to %s", b.userName(who))
	}
	fmt.Println("claimed")
	return nil
}
