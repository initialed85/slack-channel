package main

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// Fixtures made outside Go: openssl enc -aes-128-cbc, key PBKDF2-SHA1("peanuts", "saltysalt", 1 round, 16 bytes),
// IV of 16 spaces, i.e. what Chrome on Linux writes as v10 when it has no keyring.
const (
	// SHA256(".slack.com") + "xoxd-not-a-real-cookie%2Ftest" (DB version 24+)
	peanutsV24Fixture = "34cc1c321001cbd03eb0a32947b5884a9d41f7cdef55a6c01c47b36fc1f51369b445970d3736ebe5c8335c7bd1447c41d5a4d77cb2b127f808f322781126b6cb"
	// "xoxd-legacy-no-hash" (DB version < 24)
	peanutsLegacyFixture = "5e8f973d6e4fd18cc0c7496f5f1eb2599581df3a9f5e9ca1e9f27d0f15471c9a"
)

func fixture(t *testing.T, prefix, h string) []byte {
	t.Helper()
	b, err := hex.DecodeString(h)
	if err != nil {
		t.Fatal(err)
	}
	return append([]byte(prefix), b...)
}

func TestDecryptChromiumCookiePeanuts(t *testing.T) {
	got, err := decryptChromiumCookie(fixture(t, "v10", peanutsV24Fixture), "peanuts", 1, 24)
	if err != nil || got != "xoxd-not-a-real-cookie%2Ftest" {
		t.Fatalf("v24: got %q, %v", got, err)
	}
	got, err = decryptChromiumCookie(fixture(t, "v10", peanutsLegacyFixture), "peanuts", 1, 18)
	if err != nil || got != "xoxd-legacy-no-hash" {
		t.Fatalf("legacy: got %q, %v", got, err)
	}
	// v11 is the same cipher with the keyring's password; the prefix alone mustn't be refused
	if got, err = decryptChromiumCookie(fixture(t, "v11", peanutsLegacyFixture), "peanuts", 1, 18); err != nil || got != "xoxd-legacy-no-hash" {
		t.Fatalf("v11: got %q, %v", got, err)
	}
}

func TestDecryptChromiumCookieHostHashStrip(t *testing.T) {
	// the same v24 ciphertext read as a pre-24 DB keeps the 32-byte host hash in front
	got, err := decryptChromiumCookie(fixture(t, "v10", peanutsV24Fixture), "peanuts", 1, 23)
	if err != nil || len(got) != 32+len("xoxd-not-a-real-cookie%2Ftest") || got[32:] != "xoxd-not-a-real-cookie%2Ftest" {
		t.Fatalf("got %d bytes, %v", len(got), err)
	}
	// a legacy plaintext shorter than the hash, read as v24, is an error rather than a panic
	if _, err := decryptChromiumCookie(fixture(t, "v10", peanutsLegacyFixture), "peanuts", 1, 24); err == nil {
		t.Fatal("want an error for a too-short v24 plaintext")
	}
}

func TestDecryptChromiumCookieErrors(t *testing.T) {
	if _, err := decryptChromiumCookie(fixture(t, "v10", peanutsV24Fixture), "not-peanuts", 1, 24); err == nil {
		t.Fatal("want an error for the wrong password")
	}
	if _, err := decryptChromiumCookie(fixture(t, "v12", peanutsV24Fixture), "peanuts", 1, 24); err == nil {
		t.Fatal("want an error for an unknown prefix")
	}
	if _, err := decryptChromiumCookie([]byte("v10abc"), "peanuts", 1, 24); err == nil {
		t.Fatal("want an error for a ragged ciphertext")
	}
}

func TestLinuxCookieDBs(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{
		"google-chrome/Default/Cookies",
		"google-chrome/Profile 2/Network/Cookies",
		"chromium/Default/Network/Cookies",
		"google-chrome/Profile 3/Preferences", // no cookie DB
	} {
		p = filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{
		filepath.Join(dir, "google-chrome/Default/Cookies"),
		filepath.Join(dir, "google-chrome/Profile 2/Network/Cookies"),
		filepath.Join(dir, "chromium/Default/Network/Cookies"),
	}
	if got := linuxCookieDBs(dir); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}
