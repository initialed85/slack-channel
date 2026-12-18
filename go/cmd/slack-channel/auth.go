package main

// Auth as "you" using the Slack web client's own credentials:
//
//   - the `d` cookie (xoxd-...), HttpOnly, read straight out of the browser's / Slack desktop app's
//     on-disk cookie DB and decrypted with the "<X> Safe Storage" key from the macOS Keychain, or on Linux from
//     the Secret Service (GNOME keyring), or Chromium's built-in "peanuts" when it has no keyring
//   - an `xoxc-` token, scraped from the HTML Slack serves to a logged-in browser (the `d` cookie is
//     what makes it logged-in), so it never needs copying around by hand
//
// The `d` cookie lasts about a year, so in practice this just works until you log out of Slack.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type cookieSource struct {
	// DBPaths are tried in order; the first with a .slack.com `d` cookie wins.
	// e.g. ~/Library/Application Support/Google/Chrome/Default/Cookies, ~/.config/google-chrome/Default/Cookies
	DBPaths         []string
	KeychainService string // macOS: e.g. "Chrome Safe Storage" / "Slack Safe Storage"
	SecretApp       string // Linux: the Secret Service "application" attribute; empty = from the path (chrome / chromium)
}

func defaultCookieSource() cookieSource {
	home, _ := os.UserHomeDir()
	s := cookieSource{KeychainService: "Chrome Safe Storage", SecretApp: os.Getenv("SLACK_COOKIE_SECRET_APPLICATION")}
	if runtime.GOOS == "linux" {
		s.DBPaths = linuxCookieDBs(filepath.Join(home, ".config"))
	} else {
		s.DBPaths = []string{filepath.Join(home, "Library/Application Support/Google/Chrome/Default/Cookies")}
	}
	if v := os.Getenv("SLACK_COOKIE_DB"); v != "" {
		s.DBPaths = []string{v}
	}
	if v := os.Getenv("SLACK_COOKIE_KEYCHAIN_SERVICE"); v != "" {
		s.KeychainService = v
	}
	return s
}

// linuxCookieDBs lists the cookie DBs of every Chrome / Chromium profile under configDir that exists, Default first.
func linuxCookieDBs(configDir string) []string {
	var out []string
	for _, browser := range []string{"google-chrome", "chromium"} {
		profiles, _ := filepath.Glob(filepath.Join(configDir, browser, "Profile *"))
		for _, profile := range append([]string{filepath.Join(configDir, browser, "Default")}, profiles...) {
			for _, rel := range []string{"Network/Cookies", "Cookies"} { // newer Chrome moved it under Network/
				if p := filepath.Join(profile, rel); fileExists(p) {
					out = append(out, p)
				}
			}
		}
	}
	return out
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

// readDCookie returns the raw (still URL-encoded, as the browser sends it) value of the `d` cookie.
func readDCookie(src cookieSource) (string, error) {
	if v := os.Getenv("SLACK_D_COOKIE"); v != "" {
		return v, nil
	}
	if len(src.DBPaths) == 0 {
		return "", fmt.Errorf("no Chrome / Chromium cookie DB found; set SLACK_COOKIE_DB, or SLACK_D_COOKIE to your Slack `d` cookie")
	}
	var errs []string
	for _, db := range src.DBPaths {
		enc, ver, err := readEncryptedDCookie(db)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		password, iterations, err := cookiePassword(src, db, enc)
		if err != nil {
			return "", err
		}
		return decryptChromiumCookie(enc, password, iterations, ver)
	}
	return "", errors.New(strings.Join(errs, "; "))
}

// readEncryptedDCookie returns the newest .slack.com `d` cookie's encrypted value from a Chromium cookie DB,
// and the DB's meta version.
func readEncryptedDCookie(db string) ([]byte, int, error) {
	// the live DB is locked by the browser; work on a copy
	tmp, err := os.CreateTemp("", "slack-channel-cookies-*.db")
	if err != nil {
		return nil, 0, err
	}
	defer os.Remove(tmp.Name())
	in, err := os.Open(db)
	if err != nil {
		tmp.Close()
		return nil, 0, fmt.Errorf("open cookie db: %w", err)
	}
	_, err = io.Copy(tmp, in)
	in.Close()
	tmp.Close()
	if err != nil {
		return nil, 0, err
	}

	encHex, err := sqliteQuery(tmp.Name(), "select hex(encrypted_value) from cookies where host_key = '.slack.com' and name = 'd' order by last_access_utc desc limit 1")
	if err != nil {
		return nil, 0, fmt.Errorf("query cookie db %s: %w", db, err)
	}
	if encHex == "" {
		return nil, 0, fmt.Errorf("no .slack.com `d` cookie in %s (logged in to Slack there?)", db)
	}
	verStr, _ := sqliteQuery(tmp.Name(), "select value from meta where key = 'version'")
	ver, _ := strconv.Atoi(verStr)
	enc, err := hex.DecodeString(encHex)
	return enc, ver, err
}

// sqliteQuery returns the first column of the first row. It uses the sqlite3 CLI, or python3's sqlite3 module where
// the CLI isn't installed (a stock Ubuntu desktop has python3 but not sqlite3).
func sqliteQuery(db, sql string) (string, error) {
	var cmd *exec.Cmd
	if _, err := exec.LookPath("sqlite3"); err == nil {
		cmd = exec.Command("sqlite3", "-readonly", db, sql)
	} else if _, err := exec.LookPath("python3"); err == nil {
		const py = "import sqlite3, sys\n" +
			"r = sqlite3.connect('file:' + sys.argv[1] + '?mode=ro', uri=True).execute(sys.argv[2]).fetchone()\n" +
			"print('' if r is None else r[0])\n"
		cmd = exec.Command("python3", "-I", "-c", py, db, sql)
	} else {
		return "", fmt.Errorf("need sqlite3 (or python3) to read the cookie DB")
	}
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// cookiePassword returns the password the cookie's key is derived from, and the PBKDF2 rounds.
//
//   - macOS (v10): the Keychain's "<X> Safe Storage" password, 1003 rounds
//   - Linux v10: the hardcoded "peanuts" (Chrome run with --password-store=basic, or no keyring), 1 round
//   - Linux v11: the Secret Service (GNOME keyring) item with application=chrome (or chromium), 1 round
func cookiePassword(src cookieSource, db string, enc []byte) (string, int, error) {
	if runtime.GOOS != "linux" {
		pw, err := exec.Command("security", "find-generic-password", "-w", "-s", src.KeychainService).Output()
		if err != nil {
			return "", 0, fmt.Errorf("read %q from keychain: %w", src.KeychainService, err)
		}
		return strings.TrimSpace(string(pw)), 1003, nil
	}
	switch prefix := string(enc[:min(3, len(enc))]); prefix {
	case "v10":
		return "peanuts", 1, nil
	case "v11":
		app := src.SecretApp
		if app == "" {
			app = "chrome"
			if strings.Contains(db, "/chromium/") {
				app = "chromium"
			}
		}
		pw, err := secretServiceLookup(map[string]string{"application": app})
		if err != nil {
			return "", 0, fmt.Errorf("read the %q Safe Storage key from the Secret Service: %w (unlock your login keyring, or set SLACK_D_COOKIE)", app, err)
		}
		return pw, 1, nil
	default:
		return "", 0, fmt.Errorf("unexpected cookie encryption prefix %q in %s", prefix, db)
	}
}

// decryptChromiumCookie implements Chromium's v10 / v11 cookie encryption: AES-128-CBC, key from PBKDF2-SHA1 over
// the password, salt "saltysalt", IV of 16 spaces; iterations is 1003 on macOS and 1 on Linux. From DB version 24
// the plaintext is prefixed with SHA256(host_key), which we drop.
func decryptChromiumCookie(enc []byte, password string, iterations, dbVersion int) (string, error) {
	if len(enc) < 3 || (string(enc[:3]) != "v10" && string(enc[:3]) != "v11") {
		return "", fmt.Errorf("unexpected cookie encryption prefix %q", enc[:min(3, len(enc))])
	}
	enc = enc[3:]
	key, err := pbkdf2.Key(sha1.New, password, []byte("saltysalt"), iterations, 16)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	if len(enc) == 0 || len(enc)%aes.BlockSize != 0 {
		return "", fmt.Errorf("bad ciphertext length %d", len(enc))
	}
	iv := []byte(strings.Repeat(" ", aes.BlockSize))
	out := make([]byte, len(enc))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, enc)

	pad := int(out[len(out)-1])
	if pad < 1 || pad > aes.BlockSize || pad > len(out) {
		return "", fmt.Errorf("bad padding (wrong keychain / keyring key?)")
	}
	out = out[:len(out)-pad]
	if dbVersion >= 24 {
		if len(out) < 32 {
			return "", fmt.Errorf("plaintext too short for v24 host hash")
		}
		out = out[32:]
	}
	return string(out), nil
}

const browserUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Safari/537.36"

var apiTokenRe = regexp.MustCompile(`"api_token":"(xoxc-[^"]+)"`)

// fetchXoxc loads a page of the Slack web client as the logged-in user and pulls the xoxc token out of the boot data.
func fetchXoxc(workspaceDomain, dCookie string) (string, error) {
	u := fmt.Sprintf("https://%s.slack.com/ssb/redirect", workspaceDomain)
	req, _ := http.NewRequest("GET", u, nil)
	req.Header.Set("Cookie", "d="+dCookie)
	// without browser-ish headers Slack answers 403
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-AU,en;q=0.9")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	m := apiTokenRe.FindSubmatch(body)
	if m == nil {
		return "", fmt.Errorf("no api_token in %s (HTTP %d, landed on %s) — is the d cookie stale?", u, resp.StatusCode, resp.Request.URL)
	}
	return string(m[1]), nil
}

// cookieTransport adds the d cookie to every Slack API call; xoxc tokens are useless without it.
type cookieTransport struct {
	d    string
	base http.RoundTripper
}

func (t *cookieTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Add("Cookie", "d="+t.d)
	return t.base.RoundTrip(r)
}
