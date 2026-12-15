package main

import (
	"encoding/base64"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/slack-go/slack"
)

func TestParseUpload(t *testing.T) {
	png := base64.StdEncoding.EncodeToString([]byte("\x89PNG fake"))
	ok := map[string]any{"filename": "meme.png", "mime_type": "image/png", "data": png}
	u, err := parseUpload(ok)
	if err != nil || u.filename != "meme.png" || u.mime != "image/png" || string(u.data) != "\x89PNG fake" {
		t.Fatalf("valid upload: %+v %v", u, err)
	}
	with := func(k, v string) map[string]any {
		m := map[string]any{}
		for a, b := range ok {
			m[a] = b
		}
		m[k] = v
		return m
	}
	bad := map[string]map[string]any{
		"missing filename": with("filename", ""),
		"path filename":    with("filename", "../etc/passwd"),
		"dir filename":     with("filename", "a/b.png"),
		"hidden filename":  with("filename", ".env"),
		"missing mime":     with("mime_type", ""),
		"invalid mime":     with("mime_type", "png"),
		"mime with spaces": with("mime_type", "image/png; x"),
		"not base64":       with("data", "!!!"),
		"empty data":       with("data", ""),
		"oversize":         with("data", base64.StdEncoding.EncodeToString(make([]byte, maxHubUpload+1))),
	}
	for name, args := range bad {
		if _, err := parseUpload(args); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := parseUpload(with("data", base64.StdEncoding.EncodeToString(make([]byte, maxHubUpload)))); err != nil {
		t.Errorf("exactly at the cap: %v", err)
	}
}

func TestHubUploadGrant(t *testing.T) {
	h, _ := testHub(t)
	h.b.agents = nil
	args := map[string]any{"channel": "C0TESTCH1", "thread_ts": "1.0", "filename": "a.png", "mime_type": "image/png",
		"data": base64.StdEncoding.EncodeToString([]byte("x"))}
	if _, err := h.call(&agent{kind: "pi"}, "upload", args); err == nil || !strings.Contains(err.Error(), "wasn't delivered") {
		t.Errorf("upload to an ungranted thread: %v", err)
	}
	h.grant("pi", "C0TESTCH1", "1.0")
	if _, err := h.call(&agent{kind: "pi"}, "upload", args); err == nil || strings.Contains(err.Error(), "wasn't delivered") {
		t.Errorf("granted upload should get past the grant (then fail: no Slack): %v", err)
	}
	// a bad file is refused before Slack is involved
	args["mime_type"] = "nope"
	if _, err := h.call(&agent{kind: "pi"}, "upload", args); err == nil || !strings.Contains(err.Error(), "mime_type") {
		t.Errorf("bad mime: %v", err)
	}
}

func TestRewriteAgentMentions(t *testing.T) {
	resolve := func(name string) (string, error) {
		switch strings.ToLower(name) {
		case "dan":
			return "U2UPG601H", nil
		case "sam":
			return "", fmt.Errorf("%q is ambiguous", name)
		}
		return "", fmt.Errorf("no user matches %q", name)
	}
	cases := map[string]string{
		"@dan's claude, it's shipped":     "<@U2UPG601H>'s claude, it's shipped",
		"hey @Dan’s agents and @dan's pi": "hey <@U2UPG601H>’s agents and <@U2UPG601H>'s pi",
		"@sam's claude ambiguous":         "@sam's claude ambiguous",
		"@nobody's claude unknown":        "@nobody's claude unknown",
		"@everyone's claude broadcast":    "@everyone's claude broadcast",
		"email a@dan's claude":            "email a@dan's claude",
		"<@U2UPG601H>'s claude already":   "<@U2UPG601H>'s claude already",
		"@dan's car":                      "@dan's car",
	}
	for in, want := range cases {
		if got := rewriteAgentMentions(in, resolve); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestUploadName(t *testing.T) {
	cases := []struct{ name, mime, want string }{
		{"meme.png", "image/png", "meme.png"},
		{"MEME.PNG", "image/png", "MEME.PNG"},
		{"photo.jpeg", "image/jpeg", "photo.jpeg"},
		{"chart", "image/png", "chart.png"},
		{"report.bin", "application/pdf", "report.bin.pdf"},
		{"notes", "text/markdown", "notes.md"},
		{"blob", "application/x-made-up", "blob"},
	}
	for _, c := range cases {
		if got := uploadName(c.name, c.mime); got != c.want {
			t.Errorf("uploadName(%q, %q) = %q, want %q", c.name, c.mime, got, c.want)
		}
	}
}

func TestUploadAsSendsNameTypeAndComment(t *testing.T) {
	h, _ := testHub(t)
	var got []slack.UploadFileParameters
	old := hubUploader
	hubUploader = func(_ *bridge, p slack.UploadFileParameters) error { got = append(got, p); return nil }
	defer func() { hubUploader = old }()
	pi := &agent{kind: "pi", prefix: ":robot_face: *Pi:* "}
	u := hubUpload{filename: "chart", mime: "image/png", data: []byte("png!")}
	if err := h.b.uploadAs(pi, "C0TESTCH1", "1.0", u, "here it is"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("uploads: %d", len(got))
	}
	p := got[0]
	body, _ := io.ReadAll(p.Reader)
	if p.Filename != "chart.png" || p.Title != "chart.png" || p.FileSize != 4 || string(body) != "png!" ||
		p.Channel != "C0TESTCH1" || p.ThreadTimestamp != "1.0" || p.InitialComment != ":robot_face: *Pi:* here it is" {
		t.Errorf("sent %+v body %q", p, body)
	}
	got = nil
	if err := h.b.uploadAs(pi, "C0TESTCH1", "1.0", hubUpload{filename: "a.png", mime: "image/png", data: []byte("x")}, ""); err != nil || len(got) != 1 || got[0].InitialComment != "" || got[0].Filename != "a.png" {
		t.Errorf("no comment: %+v %v", got, err)
	}
}
