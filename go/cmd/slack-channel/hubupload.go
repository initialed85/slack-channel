package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"mime"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/slack-go/slack"
)

// maxHubUpload caps what a hub agent can upload in one call (decoded bytes).
const maxHubUpload = 20 << 20

var mimeRe = regexp.MustCompile(`^[a-z]+/[a-z0-9][a-z0-9.+-]*$`)

type hubUpload struct {
	filename, mime string
	data           []byte
}

// parseUpload checks an upload call's file before anything touches Slack: a plain file name, a MIME type, and
// base64 data no bigger than maxHubUpload.
func parseUpload(args map[string]any) (hubUpload, error) {
	u := hubUpload{filename: hubArg(args, "filename"), mime: strings.ToLower(hubArg(args, "mime_type"))}
	if u.filename == "" || u.filename != filepath.Base(u.filename) || strings.HasPrefix(u.filename, ".") || len(u.filename) > 255 {
		return u, fmt.Errorf("upload: filename must be a plain file name, got %q", u.filename)
	}
	if !mimeRe.MatchString(u.mime) {
		return u, fmt.Errorf("upload: mime_type must look like image/png, got %q", u.mime)
	}
	enc := hubArg(args, "data")
	if base64.StdEncoding.DecodedLen(len(enc)) > maxHubUpload+3 {
		return u, fmt.Errorf("upload: file is over %d MB", maxHubUpload>>20)
	}
	data, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return u, fmt.Errorf("upload: data isn't base64: %v", err)
	}
	if len(data) == 0 {
		return u, fmt.Errorf("upload: data is empty")
	}
	if len(data) > maxHubUpload {
		return u, fmt.Errorf("upload: file is over %d MB", maxHubUpload>>20)
	}
	u.data = data
	return u, nil
}

// preferredExt is the extension used for common types, where mime.ExtensionsByType offers several.
var preferredExt = map[string]string{
	"image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif", "image/webp": ".webp", "image/svg+xml": ".svg",
	"application/pdf": ".pdf", "text/plain": ".txt", "text/markdown": ".md", "text/csv": ".csv", "text/html": ".html",
	"application/json": ".json", "video/mp4": ".mp4", "application/zip": ".zip",
}

// uploadName is the file name Slack sees. Slack's upload (files.getUploadURLExternal / completeUploadExternal)
// takes no content type: it infers the type from the file name. So when the name's extension doesn't already
// belong to mime_type, the type's canonical extension is appended ("chart" + image/png -> "chart.png"). An
// unknown type (no registered extension) keeps the name as given.
func uploadName(filename, mimeType string) string {
	ext := strings.ToLower(filepath.Ext(filename))
	if ext != "" {
		if t := mime.TypeByExtension(ext); t != "" {
			if mt, _, err := mime.ParseMediaType(t); err == nil && mt == mimeType {
				return filename
			}
		}
	}
	want := preferredExt[mimeType]
	if want == "" {
		exts, _ := mime.ExtensionsByType(mimeType)
		if len(exts) == 0 {
			return filename
		}
		want = exts[0]
	}
	if ext == want {
		return filename
	}
	return filename + want
}

// hubUploader sends the upload to Slack; tests swap it to see what would have been sent.
var hubUploader = func(b *bridge, p slack.UploadFileParameters) error {
	_, err := b.client().UploadFile(p)
	return err
}

// uploadAs posts a file into a thread as agent a, with its marker on the comment.
func (b *bridge) uploadAs(a *agent, channel, threadTS string, u hubUpload, comment string) error {
	if comment != "" {
		comment = a.prefix + b.defuseAs(a, stripReplyPrefix(comment))
	}
	name := uploadName(u.filename, u.mime)
	return hubUploader(b, slack.UploadFileParameters{
		Reader: bytes.NewReader(u.data), FileSize: len(u.data), Filename: name, Title: name,
		Channel: channel, ThreadTimestamp: threadTS, InitialComment: comment,
	})
}

// plainAgentMentionRe is "@dan's claude" typed as plain text: bridges only answer "<@U…>'s claude".
var plainAgentMentionRe = regexp.MustCompile(`(?i)(^|[\s(])@([a-z0-9][a-z0-9._-]*)(\s*['\x{2019}]s\s+(?:claude|agents|codex|pi)\b)`)

// rewriteAgentMentions turns "@name's claude" into "<@ID>'s claude" when name resolves to exactly one user, so a
// hub agent's relay reaches the other person's bridge. Names that don't resolve (or aren't unique) are left alone.
func rewriteAgentMentions(text string, resolve func(string) (string, error)) string {
	return plainAgentMentionRe.ReplaceAllStringFunc(text, func(m string) string {
		p := plainAgentMentionRe.FindStringSubmatch(m)
		if strings.EqualFold(p[2], "everyone") {
			return m
		}
		id, err := resolve(p[2])
		if err != nil || !userIDRe.MatchString(id) {
			return m
		}
		return p[1] + "<@" + id + ">" + p[3]
	})
}
