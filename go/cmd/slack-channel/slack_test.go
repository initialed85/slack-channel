package main

import (
	"testing"

	"github.com/slack-go/slack"
)

func TestRTMAlive(t *testing.T) {
	alive := []any{&slack.HelloEvent{}, &slack.LatencyReport{}, &slack.MessageEvent{}, &slack.ConnectedEvent{}}
	for _, d := range alive {
		if !rtmAlive(slack.RTMEvent{Data: d}) {
			t.Errorf("%T should count as alive", d)
		}
	}
	dead := []any{&slack.ConnectingEvent{}, &slack.ConnectionErrorEvent{}, &slack.DisconnectedEvent{}}
	for _, d := range dead {
		if rtmAlive(slack.RTMEvent{Data: d}) {
			t.Errorf("%T shouldn't count as alive", d)
		}
	}
}
