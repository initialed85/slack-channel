package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/slack-go/slack"
)

var (
	fakePNG = []byte("\x89PNG\r\n\x1a\n fake image bytes")
	fakePDF = []byte("%PDF-1.4 fake")
)

// fakeSlack plays the bits of Slack's API the hub's file handling uses: one message (1.2 in C0TESTCH1) with an image
// and a PDF, files.info, the files' private download URLs, and search.messages.
func fakeSlack(t *testing.T) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	file := func(id, name, mime string, data []byte) map[string]any {
		return map[string]any{"id": id, "name": name, "mimetype": mime, "size": len(data),
			"url_private": srv.URL + "/files/" + id, "url_private_download": srv.URL + "/files/" + id + "?dl=1"}
	}
	files := func() []any {
		return []any{file("F0PIC0001", "my pic.png", "image/png", fakePNG), file("F0DOC0001", "notes.pdf", "application/pdf", fakePDF)}
	}
	reply := func(w http.ResponseWriter, v map[string]any) {
		v["ok"] = true
		_ = json.NewEncoder(w).Encode(v)
	}
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch {
		case r.URL.Path == "/conversations.history":
			reply(w, map[string]any{"messages": []any{map[string]any{"type": "message", "ts": "1.2", "user": "U1", "text": "look", "files": files()}}})
		case r.URL.Path == "/files.info":
			for _, f := range files() {
				if f.(map[string]any)["id"] == r.Form.Get("file") {
					reply(w, map[string]any{"file": f})
					return
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "file_not_found"})
		case r.URL.Path == "/files/F0PIC0001":
			_, _ = w.Write(fakePNG)
		case r.URL.Path == "/files/F0DOC0001":
			_, _ = w.Write(fakePDF)
		case r.URL.Path == "/search.messages":
			reply(w, map[string]any{"messages": map[string]any{"total": 1, "paging": map[string]any{"pages": 1},
				"matches": []any{map[string]any{"ts": "1.2", "user": "U1", "text": "look", "channel": map[string]any{"id": "C0TESTCH1", "name": "test"},
					"permalink": "https://x.slack.com/archives/C0TESTCH1/p12", "files": files()}}}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// slackUp points the hub's bridge at the fake Slack and marks it logged in.
func slackUp(h *hub, srv *httptest.Server) {
	h.b.api = slack.New("xoxc-test", slack.OptionAPIURL(srv.URL+"/"))
	h.b.token, h.b.webAPIBase = "xoxc-test", srv.URL+"/"
	h.b.names.Store("U1", "Ed")
	h.b.slackUp.Store(true)
}

func TestHubRequestCarriesImages(t *testing.T) {
	h, url := testHub(t)
	srv := fakeSlack(t)
	ws, _ := dialHub(t, url, hubMsg{Type: "register", Kind: "pi", Name: "slack", Token: "s3cret"})
	slackUp(h, srv)
	if err := h.deliver("pi", "req-1", "look at this", map[string]string{"channel": "C0TESTCH1", "ts": "1.2", "agent": "pi"}); err != nil {
		t.Fatal(err)
	}
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, raw, err := ws.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{srv.URL, "url_private", "xoxc"} {
		if bytes.Contains(raw, []byte(leak)) {
			t.Errorf("the request must not carry %q: %s", leak, raw)
		}
	}
	var req hubMsg
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatal(err)
	}
	if len(req.Files) != 1 {
		t.Fatalf("want just the image (not the PDF), got %+v", req.Files)
	}
	f := req.Files[0]
	if f.ID != "F0PIC0001" || f.Name != "my_pic.png" || f.Mime != "image/png" || !bytes.Equal(f.Data, fakePNG) || f.Size != len(fakePNG) {
		t.Errorf("image: %+v", f)
	}
	if !strings.Contains(string(raw), `"data":"iVBORw`) {
		t.Errorf("data should go as base64: %s", raw)
	}

	// a reaction or an edit isn't a message with images to show
	for _, kind := range []string{"reaction", "edit"} {
		if got := h.b.requestImages(map[string]string{"channel": "C0TESTCH1", "ts": "1.2", "kind": kind}); got != nil {
			t.Errorf("%s: %+v", kind, got)
		}
	}
}

func TestHubFileTool(t *testing.T) {
	h, url := testHub(t)
	srv := fakeSlack(t)
	ws, _ := dialHub(t, url, hubMsg{Type: "register", Kind: "pi", Name: "slack", Token: "s3cret"})
	slackUp(h, srv)
	call := func(id string, args map[string]any) (hubMsg, []byte) {
		t.Helper()
		_ = ws.WriteJSON(hubMsg{Type: "call", ID: id, Tool: "file", Args: args})
		_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, raw, err := ws.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		var m hubMsg
		_ = json.Unmarshal(raw, &m)
		return m, raw
	}
	// read-only, like read and history: no grant needed
	m, raw := call("c1", map[string]any{"id": "F0DOC0001"})
	if m.Type != "result" || m.ID != "c1" || m.Error != "" || m.File == nil || !bytes.Equal(m.File.Data, fakePDF) || m.File.Mime != "application/pdf" || m.File.Name != "notes.pdf" {
		t.Fatalf("file: %s", raw)
	}
	if bytes.Contains(raw, []byte(srv.URL)) || bytes.Contains(raw, []byte("url_private")) {
		t.Errorf("the result must not carry the file's URL: %s", raw)
	}
	if m, _ := call("c2", map[string]any{"id": "../../etc"}); m.Error == "" || m.File != nil {
		t.Errorf("a bad id should be refused: %+v", m)
	}
	if m, _ := call("c3", map[string]any{"id": "F0NOPE0001"}); !strings.Contains(m.Error, "file_not_found") {
		t.Errorf("unknown file: %+v", m)
	}
}

func TestSearchListsAttachments(t *testing.T) {
	h, _ := testHub(t)
	slackUp(h, fakeSlack(t))
	out, err := h.b.search(searchOpts{query: "look", limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`[attachment "my pic.png" (image/png, F0PIC0001, 25 bytes): not downloaded`, `[attachment "notes.pdf" (application/pdf, F0DOC0001, 13 bytes)`} {
		if !strings.Contains(out, want) {
			t.Errorf("CLI search: missing %q in:\n%s", want, out)
		}
	}
	out, err = h.b.search(searchOpts{query: "look", limit: 5, files: filesRemote})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"{{slack-file F0PIC0001 image/png my_pic.png}}", "{{slack-file F0DOC0001 application/pdf notes.pdf}}"} {
		if !strings.Contains(out, want) {
			t.Errorf("hub search: missing %q in:\n%s", want, out)
		}
	}
}

func TestRemoteAttachmentLines(t *testing.T) {
	b := &bridge{}
	msgs := []slack.Message{{Msg: slack.Msg{Timestamp: "1.2", Username: "bot", Files: []slack.File{
		{ID: "F0PIC0001", Name: "../../.bashrc pic?.png", Mimetype: "image/png", Size: 10},
		{ID: "F0ODD0001", Name: "x", Mimetype: "weird type", Size: 10},
		{ID: "F0BIG0001", Name: "huge.mov", Mimetype: "video/quicktime", Size: maxDownloadBytes + 1},
	}}}}
	out := b.renderFor("C1", msgs, true, filesRemote)
	for _, want := range []string{
		"{{slack-file F0PIC0001 image/png _.._.bashrc_pic_.png}}", // no slash, no leading dot
		"{{slack-file F0ODD0001 application/octet-stream x}}",
		`[attachment "huge.mov" (video/quicktime, F0BIG0001, 26214401 bytes): too big to fetch]`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "saved to") {
		t.Errorf("remote mode must not download here:\n%s", out)
	}
	if got := b.render("C1", msgs[:1], true, false); !strings.Contains(got, "not downloaded; add --files / files=true") {
		t.Errorf("local listing changed:\n%s", got)
	}
}
