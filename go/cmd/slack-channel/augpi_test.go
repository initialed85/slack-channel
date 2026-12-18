package main

import (
	"strings"
	"testing"
	"time"

	"github.com/slack-go/slack"
)

func testAugPi(t *testing.T) (*bridge, *agent, *agent) {
	t.Helper()
	b := testAllAgents(t)
	t.Setenv("SLACK_CHANNEL_AGENTS", "claude,codex,pi,augpi")
	t.Setenv("SLACK_CHANNEL_AUGPI_FOLLOW_MODE", "follow") // must be ignored
	as, err := loadAgents()
	if err != nil {
		t.Fatal(err)
	}
	b.agents = as
	b.peerCodex = true
	return b, b.agent("augpi"), b.agent("pi")
}

// Only Ed's own typed "@aug-pi" reaches Augie's Pi, and it never takes Ed's "@pi".
func TestAugPiOnlyItsOwnTagFromEd(t *testing.T) {
	b, aug, pi := testAugPi(t)
	if aug == nil || aug.follow {
		t.Fatalf("augpi should be configured and never follow, got %+v", aug)
	}
	if b.matchAgentTrigger(aug, "@aug-pi put some armour in the chest") == nil {
		t.Error("@aug-pi should reach it")
	}
	if b.matchAgentTrigger(pi, "@aug-pi put some armour in the chest") != nil {
		t.Error("@aug-pi must not reach Ed's own Pi")
	}
	for _, text := range []string{
		"@pi what's up",
		"everyone's agents: roll call",
		"everyone's augpi hi",
		"<@UME>'s agents roll call",
		"<@UME>'s augpi hi",
		"try `@aug-pi hi` later", // code
	} {
		if b.matchAgentTrigger(aug, text) != nil {
			t.Errorf("%q must not reach augpi", text)
		}
	}
}

func TestAugPiNoPeerDelegateOrAgentRoute(t *testing.T) {
	b, aug, _ := testAugPi(t)
	b.delegates = map[string]bool{"UDAN": true}
	b.wsDelegates = map[string]bool{"UAARON": true}
	for _, user := range []string{"UDAN", "UAARON", "UEVE"} {
		for _, text := range []string{"@aug-pi hi", "<@UME>'s agents hi", "everyone's agents hi", replyPrefix + "@aug-pi hi"} {
			e := &slack.MessageEvent{Msg: slack.Msg{User: user, Channel: "C1", Timestamp: "2.2", ThreadTimestamp: "1.1", Text: text}}
			for _, a := range b.peerHubAgents(e) {
				if a.kind == "augpi" {
					t.Errorf("%s %q reached augpi", user, text)
				}
			}
		}
	}
	if b.agentPostAddresses(aug, "@aug-pi", replyPrefix+"@aug-pi over to you") {
		t.Error("an agent's post (even from Ed's account) must not reach augpi")
	}
}

func TestAugPiNoUntaggedFollowUp(t *testing.T) {
	b, aug, _ := testAugPi(t)
	b.engaged.touch(engagedKey("augpi", "C1", "1.1"))
	if b.followUp(aug, "C1", "1.1", "and some diamonds too") {
		t.Error("an untagged follow-up must not reach augpi")
	}
	if a := b.lastAddressed("C1", "1.1", "and some diamonds too"); a != nil && a.kind == "augpi" {
		t.Error("augpi must never be the follow-up target")
	}
}

// On the hub it can only post, react and read in threads it was sent: nothing else of Ed's Slack.
func TestAugPiHubToolsConfined(t *testing.T) {
	b, aug, _ := testAugPi(t)
	h := &hub{b: b, conns: map[string]*hubConn{}, grants: map[string]map[string]time.Time{}}
	for _, tool := range []string{"history", "search", "channel", "user", "members"} {
		if _, err := h.call(aug, tool, map[string]any{"channel": "C0OTHER1", "query": "x", "user": "UDAN"}); err == nil || !strings.Contains(err.Error(), "isn't available") {
			t.Errorf("%s: want refused, got %v", tool, err)
		}
	}
	if _, err := h.call(aug, "read", map[string]any{"channel": "C0OTHER1", "ts": "9.9"}); err == nil {
		t.Error("read of a thread it wasn't sent should be refused")
	}
	if _, err := h.call(aug, "say", map[string]any{"channel": "C0OTHER1", "thread_ts": "9.9", "text": "hi"}); err == nil {
		t.Error("say in a thread it wasn't sent should be refused")
	}
}

// Codex round 1: it's delivered over the hub; no trigger override, look reaction or look-DM shortcut.
func TestAugPiHardening(t *testing.T) {
	t.Setenv("SLACK_CHANNEL_AUGPI_TRIGGER", ".*")
	t.Setenv("SLACK_CHANNEL_AUGPI_LOOK_REACTION", "eyes")
	b, aug, _ := testAugPi(t)
	if b.matchAgentTrigger(aug, "hello there") != nil {
		t.Error("SLACK_CHANNEL_AUGPI_TRIGGER must be ignored")
	}
	if aug.look != "" {
		t.Errorf("augpi has a look reaction %q", aug.look)
	}
	if err := b.deliverAgent("augpi", "1", "hi", map[string]string{"channel": "C1", "ts": "1.1"}); err == nil || strings.Contains(err.Error(), "no delivery") {
		t.Errorf("augpi should go via the hub, got %v", err)
	}
	b.lookChannel = "D0LOOK"
	h := &hub{b: b, conns: map[string]*hubConn{}, grants: map[string]map[string]time.Time{}}
	if h.granted("augpi", "D0LOOK", "5.5") {
		t.Error("the look DM must not be open to augpi")
	}
	if !h.granted("pi", "D0LOOK", "5.5") {
		t.Error("the look DM stays open to Ed's own Pi")
	}
}

// Codex round 2: the reply instructions name the tag that actually reaches it.
func TestAugPiHowToTag(t *testing.T) {
	b, aug, _ := testAugPi(t)
	out := hubHowTo("Ed", map[string]string{"channel": "C1", "ts": "1.2", "agent": "augpi"})
	if !strings.Contains(out, `"@aug-pi ..."`) {
		t.Fatalf("want the @aug-pi tag in:\n%s", out)
	}
	if b.matchAgentTrigger(aug, "@aug-pi more please") == nil {
		t.Error("the advertised tag should trigger it")
	}
}
