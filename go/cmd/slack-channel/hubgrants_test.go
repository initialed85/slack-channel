package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A daemon restart must not drop the threads an agent was already granted.
func TestGrantsSurviveARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub-grants.json")
	h := &hub{grants: map[string]map[string]time.Time{}, grantsPath: path}
	h.grant("pi", "D1", "100.1")
	undo := h.grantAll("pi", [][2]string{{"C2", "200.2"}})
	undo() // a failed send takes its grant back, on disk too

	restarted := &hub{grants: map[string]map[string]time.Time{}, grantsPath: path}
	restarted.loadGrants()
	if !restarted.granted("pi", "D1", "100.1") {
		t.Fatal("grant lost across restart")
	}
	if restarted.granted("pi", "C2", "200.2") {
		t.Fatal("an undone grant came back after restart")
	}
}

func TestExpiredGrantsAreNotRestored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub-grants.json")
	old := time.Now().Add(-grantTTL - time.Minute).UTC().Format(time.RFC3339Nano)
	if err := os.WriteFile(path, []byte(`{"pi":{"D1/1.1":"`+old+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	h := &hub{grants: map[string]map[string]time.Time{}, grantsPath: path}
	h.loadGrants()
	if h.granted("pi", "D1", "1.1") {
		t.Fatal("expired grant restored")
	}
}

func TestBadGrantsFileStartsEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub-grants.json")
	_ = os.WriteFile(path, []byte("not json"), 0o600)
	h := &hub{grants: map[string]map[string]time.Time{}, grantsPath: path}
	h.loadGrants() // must not panic
	if h.granted("pi", "D1", "1.1") {
		t.Fatal("granted from a bad file")
	}
}
