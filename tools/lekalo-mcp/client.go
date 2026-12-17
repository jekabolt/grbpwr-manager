package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// client talks to the lekalo admin HTTP API (grpc-gateway JSON) as one team member.
//
// Auth: the only stored secret is a ROOT session token (30 days, revocable from the profile's
// sessions list), kept in the macOS Keychain by `lekalo-mcp login`. Every hour it is exchanged for
// a team token through the same hand-off the web app uses (issue-handoff → exchange-handoff).
type client struct {
	api  string // https://api.beta.lekalo.studio
	team string // team slug, e.g. grbpwr
	http *http.Client

	mu        sync.Mutex
	teamTok   string
	teamUntil time.Time
}

var errNoLogin = errors.New("not signed in: run `lekalo-mcp login` in a terminal")

func newClient(api, team string) *client {
	return &client{api: strings.TrimRight(api, "/"), team: team, http: &http.Client{Timeout: 5 * time.Minute}}
}

type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string { return fmt.Sprintf("lekalo api %d: %s", e.Status, e.Message) }

// raw sends one request. token "" = no auth header.
func (c *client) raw(ctx context.Context, method, path, token, contentType string, body io.Reader) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.api+path, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Grpc-Metadata-X-Team", c.team)
	if token != "" {
		req.Header.Set("Grpc-Metadata-Authorization", "Bearer "+token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Message string `json:"message"`
			Error   string `json:"error"`
		}
		_ = json.Unmarshal(b, &e)
		msg := e.Message
		if msg == "" {
			msg = e.Error
		}
		if msg == "" {
			msg = strings.TrimSpace(string(b))
		}
		return nil, &apiError{Status: resp.StatusCode, Message: msg}
	}
	return b, nil
}

func jsonBody(v any) (io.Reader, error) {
	if v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return bytes.NewReader(b), nil
}

// signIn exchanges a login and password for a root token (used only by `login`).
func (c *client) signIn(ctx context.Context, login, password string) (string, error) {
	body, _ := jsonBody(map[string]any{"login": login, "password": password, "target": "SIGN_IN_TARGET_ROOT"})
	b, err := c.raw(ctx, http.MethodPost, "/api/auth/sign-in", "", "application/json", body)
	if err != nil {
		return "", err
	}
	var r struct {
		Token string `json:"token"`
		Teams []struct {
			Slug string `json:"slug"`
		} `json:"teams"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return "", err
	}
	if r.Token == "" {
		return "", errors.New("sign-in returned no token (deleted account or operator second step)")
	}
	member := false
	for _, t := range r.Teams {
		member = member || t.Slug == c.team
	}
	if !member {
		return "", fmt.Errorf("this account is not a member of team %q", c.team)
	}
	return r.Token, nil
}

// signOut ends the root session the stored token belongs to.
func (c *client) signOut(ctx context.Context, root string) error {
	body, _ := jsonBody(map[string]any{})
	_, err := c.raw(ctx, http.MethodPost, "/api/auth/sign-out", root, "application/json", body)
	return err
}

// teamToken returns a live team token, minting one from the root token when needed.
func (c *client) teamToken(ctx context.Context, force bool) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !force && c.teamTok != "" && time.Now().Before(c.teamUntil) {
		return c.teamTok, nil
	}
	root, err := keychainGet(c.api)
	if err != nil || root == "" {
		return "", errNoLogin
	}
	body, _ := jsonBody(map[string]any{"team_slug": c.team})
	b, err := c.raw(ctx, http.MethodPost, "/api/auth/issue-handoff", root, "application/json", body)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.Status == http.StatusUnauthorized {
			return "", fmt.Errorf("%w (the stored session ended)", errNoLogin)
		}
		return "", err
	}
	var h struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(b, &h); err != nil || h.Code == "" {
		return "", errors.New("hand-off returned no code")
	}
	body, _ = jsonBody(map[string]any{"code": h.Code})
	b, err = c.raw(ctx, http.MethodPost, "/api/auth/exchange-handoff", "", "application/json", body)
	if err != nil {
		return "", err
	}
	var t struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(b, &t); err != nil || t.Token == "" {
		return "", errors.New("hand-off exchange returned no token")
	}
	c.teamTok = t.Token
	c.teamUntil = jwtExpiry(t.Token).Add(-2 * time.Minute)
	return c.teamTok, nil
}

// jwtExpiry reads exp without verifying (the server verifies); 50 minutes when unreadable.
func jwtExpiry(tok string) time.Time {
	fallback := time.Now().Add(50 * time.Minute)
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return fallback
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return fallback
	}
	var c struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(b, &c) != nil || c.Exp == 0 {
		return fallback
	}
	return time.Unix(c.Exp, 0)
}

// call does an authenticated JSON request and decodes the answer into out (nil = discard).
// A 401 re-mints the team token once.
func (c *client) call(ctx context.Context, method, path string, in, out any) error {
	b, err := c.authed(ctx, func(tok string) ([]byte, error) {
		body, err := jsonBody(in)
		if err != nil {
			return nil, err
		}
		ct := ""
		if body != nil {
			ct = "application/json"
		}
		return c.raw(ctx, method, path, tok, ct, body)
	})
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

func (c *client) authed(ctx context.Context, do func(tok string) ([]byte, error)) ([]byte, error) {
	tok, err := c.teamToken(ctx, false)
	if err != nil {
		return nil, err
	}
	b, err := do(tok)
	var ae *apiError
	if errors.As(err, &ae) && ae.Status == http.StatusUnauthorized {
		if tok, err = c.teamToken(ctx, true); err != nil {
			return nil, err
		}
		return do(tok)
	}
	return b, err
}

// uploadFile streams a local file into the files library (POST /api/files/upload: meta → file).
// Returns the stored file object.
func (c *client) uploadFile(ctx context.Context, path, name string) (map[string]any, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		return nil, fmt.Errorf("%s is a directory", path)
	}
	if name == "" {
		name = filepath.Base(path)
	}
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	ctype := http.DetectContentType(head[:n])
	if ext := strings.ToLower(filepath.Ext(name)); ext != "" {
		if byExt := mimeByExt(ext); byExt != "" {
			ctype = byExt
		}
	}
	b, err := c.authed(ctx, func(tok string) ([]byte, error) {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		pr, pw := io.Pipe()
		mw := multipart.NewWriter(pw)
		go func() {
			err := func() error {
				mh := textproto.MIMEHeader{}
				mh.Set("Content-Disposition", `form-data; name="meta"`)
				mh.Set("Content-Type", "application/json")
				w, err := mw.CreatePart(mh)
				if err != nil {
					return err
				}
				meta, _ := json.Marshal(map[string]any{"file_name": name, "topic_ids": []int{}, "new_topics": []string{}})
				if _, err := w.Write(meta); err != nil {
					return err
				}
				fh := textproto.MIMEHeader{}
				fh.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, name))
				fh.Set("Content-Type", ctype)
				w, err = mw.CreatePart(fh)
				if err != nil {
					return err
				}
				if _, err := io.Copy(w, f); err != nil {
					return err
				}
				return mw.Close()
			}()
			pw.CloseWithError(err)
		}()
		return c.raw(ctx, http.MethodPost, "/api/files/upload", tok, mw.FormDataContentType(), pr)
	})
	if err != nil {
		return nil, err
	}
	var r struct {
		File map[string]any `json:"file"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}
	if r.File == nil {
		return nil, errors.New("upload returned no file")
	}
	return r.File, nil
}

func mimeByExt(ext string) string {
	switch ext {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".svg":
		return "image/svg+xml"
	case ".pdf":
		return "application/pdf"
	case ".md":
		return "text/markdown"
	case ".txt":
		return "text/plain"
	case ".csv":
		return "text/csv"
	case ".json":
		return "application/json"
	case ".mp4":
		return "video/mp4"
	case ".mov":
		return "video/quicktime"
	case ".dxf":
		return "image/vnd.dxf"
	case ".zip":
		return "application/zip"
	}
	return ""
}

func q(v url.Values) string {
	if len(v) == 0 {
		return ""
	}
	return "?" + v.Encode()
}
