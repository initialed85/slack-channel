package main

import (
	"encoding/base64"
	"testing"
)

// An upload at the cap must fit in one hub message once base64'd and wrapped in JSON.
func TestHubReadLimitFitsAMaxUpload(t *testing.T) {
	encoded := base64.StdEncoding.EncodedLen(maxHubUpload)
	if envelope := 64 << 10; encoded+envelope > hubReadLimit {
		t.Fatalf("hubReadLimit %d is too small for a %d-byte upload (%d base64 + envelope)", hubReadLimit, maxHubUpload, encoded)
	}
}
