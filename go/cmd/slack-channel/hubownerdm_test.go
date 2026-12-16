package main

import (
	"testing"
	"time"
)

// Agents may post anywhere in the owner's private DM (the look channel), and nowhere else unless granted.
func TestOwnerDMIsOpenToAgents(t *testing.T) {
	h := &hub{b: &bridge{lookChannel: "D0OWNER"}, grants: map[string]map[string]time.Time{}}
	if !h.granted("pi", "D0OWNER", topLevel) {
		t.Fatal("top-level in the owner's DM should be allowed")
	}
	if !h.granted("pi", "D0OWNER", "123.456") {
		t.Fatal("any thread in the owner's DM should be allowed")
	}
	if h.granted("pi", "C0PUBLIC", topLevel) || h.granted("pi", "D0OTHER", "1.1") {
		t.Fatal("other channels must stay fenced")
	}
	off := &hub{b: &bridge{}, grants: map[string]map[string]time.Time{}}
	if off.granted("pi", "D0OWNER", topLevel) {
		t.Fatal("with no look channel set, nothing is open")
	}
}
