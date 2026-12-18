package main

// Files for hub agents. A remote agent (Pi) can't open this machine's files, and must never see the Slack token or
// a file's url_private link, so the bridge downloads with its token and sends the bytes over the hub:
//
//   - a request's own images ride along with it (hubMsg.Files), for the agent to show its model as images
//   - read, history and search mark each attachment {{slack-file <id> <mime> <name>}} (see remoteFileMarker); the
//     agent's extension fetches what it wants with the file tool and saves it on its machine
//
// Both are capped at maxDownloadBytes, and names are made safe as download does.

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"

	"github.com/slack-go/slack"
)

// hubFile is one file's bytes as the hub sends them; Data goes over the wire as base64.
type hubFile struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Mime string `json:"mime_type"`
	Size int    `json:"size"`
	Data []byte `json:"data"`
}

// onHub says whether an agent kind is reached through the hub (and so can't open files on this machine).
func onHub(kind string) bool { return kind == "pi" || kind == "augpi" }

var fileIDRe = regexp.MustCompile(`^F[A-Z0-9]{6,20}$`)

// cappedBuffer refuses to grow past max, so a file that lied about its size can't run away with memory.
type cappedBuffer struct {
	bytes.Buffer
	max int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.Len()+len(p) > c.max {
		return 0, fmt.Errorf("over %d MB", c.max>>20)
	}
	return c.Buffer.Write(p)
}

// fetchFile downloads a file into memory with the bridge's token, for sending over the hub.
func (b *bridge) fetchFile(f slack.File) (hubFile, error) {
	out := hubFile{ID: f.ID, Name: safeFileName(f.Name), Mime: f.Mimetype, Size: f.Size}
	if !mimeRe.MatchString(out.Mime) {
		out.Mime = "application/octet-stream"
	}
	if f.Size > maxDownloadBytes {
		return out, fmt.Errorf("%s is too big (%d bytes)", f.ID, f.Size)
	}
	u := f.URLPrivateDownload
	if u == "" {
		u = f.URLPrivate
	}
	if u == "" {
		return out, fmt.Errorf("%s has no download URL", f.ID)
	}
	api := b.client()
	if api == nil {
		return out, fmt.Errorf("not connected")
	}
	buf := &cappedBuffer{max: maxDownloadBytes}
	if err := api.GetFile(u, buf); err != nil {
		return out, fmt.Errorf("download %s: %w", f.ID, err)
	}
	out.Data, out.Size = buf.Bytes(), buf.Len()
	return out, nil
}

// fileByID is the hub's file tool: one file's bytes by its id (as listed in read, history and search).
func (b *bridge) fileByID(id string) (hubFile, error) {
	if !fileIDRe.MatchString(id) {
		return hubFile{}, fmt.Errorf("file: id must look like F0123ABCD, got %q", id)
	}
	api := b.client()
	if api == nil || !b.slackUp.Load() {
		return hubFile{}, fmt.Errorf("Slack is reconnecting; try this again in a minute")
	}
	f, _, _, err := api.GetFileInfo(id, 0, 0)
	if err != nil {
		return hubFile{}, fmt.Errorf("file %s: %w", id, err)
	}
	return b.fetchFile(*f)
}

// requestImages are the images on the message a request is about, to hand a hub agent with it: only for a message
// you wrote (a tagged request or a follow-up), and no more than maxDownloadBytes in all. A failure leaves them out;
// the request still goes, with the images' markers in its text.
func (b *bridge) requestImages(meta map[string]string) []hubFile {
	if b == nil || b.client() == nil || meta["channel"] == "" || meta["ts"] == "" || (meta["kind"] != "" && meta["kind"] != "followup") {
		return nil
	}
	m, err := b.message(meta["channel"], meta["ts"])
	if err != nil {
		logf("hub: request images for %s/%s: %v", meta["channel"], meta["ts"], err)
		return nil
	}
	var out []hubFile
	total := 0
	for _, f := range m.Files {
		if !strings.HasPrefix(f.Mimetype, "image/") || total+f.Size > maxDownloadBytes {
			continue
		}
		hf, err := b.fetchFile(f)
		if err != nil {
			logf("hub: request image %s: %v", f.ID, err)
			continue
		}
		if total+len(hf.Data) > maxDownloadBytes {
			continue
		}
		total += len(hf.Data)
		out = append(out, hf)
	}
	return out
}
