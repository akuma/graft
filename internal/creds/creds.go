// Package creds resolves provider credentials.
//
// An api-key comes from an environment variable or secrets.toml. A borrowed
// credential is read from another CLI's auth file and never written back, so
// that CLI keeps owning refresh.
package creds

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/akuma/graft/internal/config"
	toml "github.com/pelletier/go-toml/v2"
	"golang.org/x/term"
)

// Error is a credential problem safe to print.
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }

func secretsPath() string { return filepath.Join(config.Home(), "secrets.toml") }

type secretsFile struct {
	Keys map[string]string `toml:"keys"`
}

func loadSecrets() (secretsFile, error) {
	path := secretsPath()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return secretsFile{}, nil
	}
	if err != nil {
		return secretsFile{}, err
	}
	var file secretsFile
	if err := toml.Unmarshal(data, &file); err != nil {
		return secretsFile{}, &Error{Msg: fmt.Sprintf("%s is not valid TOML: %v", path, err)}
	}
	return file, nil
}

// Slots reports stored key names and their lengths, never the values.
func Slots() (map[string]int, error) {
	file, err := loadSecrets()
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	for name, value := range file.Keys {
		out[name] = len(value)
	}
	return out, nil
}

// SaveSecret stores an API key with mode 0600, preserving other slots.
func SaveSecret(name, value string) (string, error) {
	file, err := loadSecrets()
	if err != nil {
		return "", err
	}
	if file.Keys == nil {
		file.Keys = map[string]string{}
	}
	file.Keys[name] = value
	var b strings.Builder
	b.WriteString("# graft secrets, keep this file private\n[keys]\n")
	for k, v := range file.Keys {
		encoded, err := json.Marshal(v)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "%s = %s\n", k, encoded)
	}
	path := secretsPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// APIKey resolves a long-lived key. The environment variable wins over the file.
func APIKey(p *config.Provider) (string, error) {
	if p.KeyEnv != "" {
		if v := os.Getenv(p.KeyEnv); v != "" {
			return v, nil
		}
	}
	file, err := loadSecrets()
	if err != nil {
		return "", err
	}
	slot := p.SecretsKey
	if slot == "" {
		slot = p.Name
	}
	if file.Keys != nil && file.Keys[slot] != "" {
		return file.Keys[slot], nil
	}
	envName := p.KeyEnv
	if envName == "" {
		envName = "an env var"
	}
	return "", &Error{Msg: fmt.Sprintf("no api key for provider %q. Set %s or run: graft key set %s\nlooked at: %s, %s:[keys].%s",
		p.Name, envName, slot, envName, secretsPath(), slot)}
}

// Session is a borrowed CLI subscription token.
type Session struct {
	Key       string
	Email     string
	ExpiresAt time.Time
	Expired   bool
}

var grokSessionMu sync.Mutex

// GrokSession reads the Grok CLI token from ~/.grok/auth.json.
// A Cursor session in the same file is ignored. An expired xAI token is
// refreshed with its refresh_token when one is present.
func GrokSession() (Session, error) {
	grokSessionMu.Lock()
	defer grokSessionMu.Unlock()
	path := filepath.Join(os.Getenv("HOME"), ".grok", "auth.json")
	store, err := readJSON(path, "run: grok login")
	if err != nil {
		return Session{}, err
	}
	var bestID string
	var best map[string]any
	var bestExp time.Time
	var bestLive bool
	for id, raw := range store {
		entry, ok := raw.(map[string]any)
		if !ok || str(entry["key"]) == "" || !grokCLIEntry(id, entry) {
			continue
		}
		exp := parseExpiry(entry["expires_at"])
		live := !exp.IsZero() && exp.After(time.Now())
		if best == nil || (live && !bestLive) || (live == bestLive && exp.After(bestExp)) {
			bestID, best, bestExp, bestLive = id, entry, exp, live
		}
	}
	if best == nil {
		return Session{}, &Error{Msg: "no subscription token in ~/.grok/auth.json; run: grok login"}
	}
	expired := !bestExp.IsZero() && !bestExp.After(time.Now())
	if expired {
		if refreshed := tryRefresh(path, bestID, best); refreshed != nil {
			best = refreshed
			bestExp = parseExpiry(best["expires_at"])
			expired = !bestExp.IsZero() && !bestExp.After(time.Now())
		}
	}
	return Session{
		Key:       str(best["key"]),
		Email:     str(best["email"]),
		ExpiresAt: bestExp,
		Expired:   expired,
	}, nil
}

var refreshAccess = func(clientID, refreshToken string) (accessToken, newRefresh string, expiresIn time.Duration, err error) {
	return oidcRefresh("https://auth.x.ai/oauth2/token", clientID, refreshToken)
}

var stdinTTY = func() bool { return term.IsTerminal(int(os.Stdin.Fd())) }

var grokLogin = func() error {
	bin, err := exec.LookPath("grok")
	if err != nil {
		return &Error{Msg: "grok not found on PATH; install Grok CLI and run: grok login"}
	}
	cmd := exec.Command(bin, "login")
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return &Error{Msg: "grok login failed: " + err.Error()}
	}
	return nil
}

// EnsureGrokSession is GrokSession, then `grok login` on a TTY when the
// borrowed Grok CLI token is missing or expired.
func EnsureGrokSession() (Session, error) {
	session, err := GrokSession()
	if err == nil && !session.Expired {
		return session, nil
	}
	if !stdinTTY() {
		if err != nil {
			return Session{}, err
		}
		return Session{}, expiredError(session)
	}
	fmt.Fprintln(os.Stderr, "graft: grok subscription login required; running `grok login`")
	if err := grokLogin(); err != nil {
		return Session{}, err
	}
	session, err = GrokSession()
	if err != nil {
		return Session{}, err
	}
	if session.Expired {
		return Session{}, expiredError(session)
	}
	return session, nil
}

// Ensure refreshes a borrowed Grok CLI login before a session starts.
func Ensure(p *config.Provider) error {
	if p.Auth != "borrow" || p.AuthSource != "grok-cli" {
		return nil
	}
	_, err := EnsureGrokSession()
	return err
}

func expiredError(session Session) error {
	email := session.Email
	if email == "" {
		email = "unknown"
	}
	return &Error{Msg: fmt.Sprintf("grok subscription token expired; run `grok login` (account: %s)", email)}
}

func tryRefresh(path, id string, entry map[string]any) map[string]any {
	rt := str(entry["refresh_token"])
	if rt == "" {
		return nil
	}
	clientID := str(entry["oidc_client_id"])
	if clientID == "" {
		if _, rest, ok := strings.Cut(id, "::"); ok {
			clientID = rest
		}
	}
	if clientID == "" {
		return nil
	}
	access, newRT, expiresIn, err := refreshAccess(clientID, rt)
	if err != nil || access == "" {
		return nil
	}
	if expiresIn <= 0 {
		expiresIn = 6 * time.Hour
	}
	entry["key"] = access
	if newRT != "" {
		entry["refresh_token"] = newRT
	}
	entry["expires_at"] = time.Now().Add(expiresIn).UTC().Format(time.RFC3339Nano)
	_ = persistEntry(path, id, entry)
	return entry
}

func persistEntry(path, id string, entry map[string]any) error {
	store, err := readJSON(path, "")
	if err != nil {
		return err
	}
	store[id] = entry
	payload, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "auth.json.*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if _, err := tmp.Write(payload); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path)
}

func oidcRefresh(tokenURL, clientID, refreshToken string) (string, string, time.Duration, error) {
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
		"client_id":     {clientID},
	}
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.PostForm(tokenURL, form)
	if err != nil {
		return "", "", 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", "", 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", 0, &Error{Msg: fmt.Sprintf("token refresh HTTP %d", resp.StatusCode)}
	}
	var out struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", "", 0, err
	}
	if out.AccessToken == "" {
		return "", "", 0, &Error{Msg: "token refresh returned no access_token"}
	}
	return out.AccessToken, out.RefreshToken, time.Duration(out.ExpiresIn) * time.Second, nil
}

func grokCLIEntry(id string, entry map[string]any) bool {
	if strings.HasPrefix(id, "cursor::") {
		return false
	}
	issuer := strings.ToLower(str(entry["oidc_issuer"]))
	if strings.Contains(issuer, "cursor.com") {
		return false
	}
	if issuer == "" {
		return true
	}
	return strings.Contains(issuer, "auth.x.ai")
}

// GrokClientVersion follows the installed Grok CLI so the proxy does not 426.
func GrokClientVersion() string {
	const fallback = "1.0.89"
	store, err := readJSON(filepath.Join(os.Getenv("HOME"), ".grok", "version.json"), "")
	if err != nil {
		return fallback
	}
	if v := str(store["version"]); v != "" {
		return v
	}
	return fallback
}

func readJSON(path, hint string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		msg := path + " not found"
		if hint != "" {
			msg += "; " + hint
		}
		return nil, &Error{Msg: msg}
	}
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, &Error{Msg: fmt.Sprintf("%s is not valid JSON: %v", path, err)}
	}
	return out, nil
}

func parseExpiry(v any) time.Time {
	switch n := v.(type) {
	case float64:
		return time.Unix(int64(n), 0)
	case string:
		t, err := time.Parse(time.RFC3339Nano, n)
		if err != nil {
			return time.Time{}
		}
		return t
	default:
		return time.Time{}
	}
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// Check returns non-fatal notes for doctor.
func Check(p *config.Provider) []string {
	switch p.Auth {
	case "borrow":
		if p.AuthSource != "grok-cli" {
			return []string{fmt.Sprintf("unknown auth_source %q", p.AuthSource)}
		}
		session, err := GrokSession()
		if err != nil {
			return []string{err.Error()}
		}
		if session.Expired {
			return []string{expiredError(session).Error()}
		}
		return nil
	case "api-key":
		if _, err := APIKey(p); err != nil {
			return []string{err.Error()}
		}
		return nil
	default:
		return []string{fmt.Sprintf("unknown auth %q", p.Auth)}
	}
}
