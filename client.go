package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultAPIBase = "https://api-euc1.plaud.ai"
	loginAPIBase   = "https://api.plaud.ai"
	v4             = "/file-app/v4"

	statusRegion   = -302
	maxResponse    = 64 << 20
	renewBeforeEnd = 10 * time.Minute
)

// Client talks to Plaud's private web API.
type Client struct {
	base      string
	loginBase string
	seed      string
	store     *store
	http      *http.Client
	timezone  string
	now       func() time.Time
	backoff   time.Duration
	// checkHost guards every address a token is sent to; tests replace it.
	checkHost func(string) error

	mu   sync.Mutex
	sess *session
}

func newClient(base string, st *store, refreshToken string) *Client {
	return &Client{
		base:      strings.TrimRight(base, "/"),
		loginBase: loginAPIBase,
		seed:      cleanToken(refreshToken),
		store:     st,
		http:      &http.Client{Timeout: 2 * time.Minute, CheckRedirect: noRedirect},
		timezone:  "UTC",
		now:       time.Now,
		backoff:   500 * time.Millisecond,
		checkHost: checkPlaudHost,
	}
}

// noRedirect keeps the bearer token on the host it was meant for.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// checkPlaudHost accepts https addresses on plaud.ai only.
func checkPlaudHost(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("not a URL")
	}
	h := strings.ToLower(u.Hostname())
	if u.Scheme != "https" || u.User != nil || (h != "plaud.ai" && !strings.HasSuffix(h, ".plaud.ai")) {
		return errors.New("must be an https address on plaud.ai")
	}
	return nil
}

func cleanToken(t string) string {
	t = strings.Trim(strings.TrimSpace(t), `"'`)
	if len(t) > 7 && strings.EqualFold(t[:7], "bearer ") {
		t = strings.TrimSpace(t[7:])
	}
	return t
}

// apiError is a refusal by Plaud. It answers HTTP 200 with a nonzero status.
type apiError struct {
	HTTP   int
	Status int
	Msg    string
}

func (e *apiError) Error() string {
	msg := e.Msg
	if msg == "" {
		msg = http.StatusText(e.HTTP)
	}
	if e.Status != 0 {
		return fmt.Sprintf("Plaud: %s (code %d)", msg, e.Status)
	}
	return fmt.Sprintf("Plaud: %s (HTTP %d)", msg, e.HTTP)
}

const statusVersionConflict = -1800313

func isStatus(err error, status int) bool {
	var e *apiError
	return errors.As(err, &e) && e.Status == status
}

var errNoSession = errors.New("not signed in to Plaud: set PLAUD_REFRESH_TOKEN or use plaud_login_send_code and plaud_login_verify")

// claims are the token fields the client relies on. The signature is Plaud's
// business; these only route requests.
type claims struct {
	Workspace string `json:"wid"`
	Member    string `json:"mid"`
	Exp       int64  `json:"exp"`
}

func parseClaims(token string) (claims, error) {
	var c claims
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return c, errors.New("the token is not a Plaud token")
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil || json.Unmarshal(b, &c) != nil {
		return c, errors.New("the token is not a Plaud token")
	}
	return c, nil
}

func (c claims) expires() time.Time { return time.Unix(c.Exp, 0) }

func (c *Client) seedHash() string {
	if c.seed == "" {
		return ""
	}
	h := sha256.Sum256([]byte(c.seed))
	return hex.EncodeToString(h[:])
}

// current returns a usable session, renewing it when it is about to end or
// when stale names a token Plaud has just rejected.
func (c *Client) current(ctx context.Context, stale string) (*session, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fresh(c.sess, stale) {
		return c.sess, nil
	}
	unlock, err := c.store.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	// Another process may have renewed the session in the meantime.
	s, err := c.store.load()
	if err != nil {
		return nil, err
	}
	if c.seed != "" && (s == nil || s.Seed != c.seedHash()) {
		if s, err = c.fromSeed(); err != nil {
			return nil, err
		}
	}
	if s == nil {
		c.sess = nil
		return nil, errNoSession
	}
	if !c.fresh(s, stale) {
		// A refresh token works once, so a cancelled call must not lose the
		// answer that carries the next one.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := c.renew(rctx, s); err != nil {
			return nil, err
		}
		c.sess = s
		if err := c.store.save(s); err != nil {
			return nil, fmt.Errorf("save session: %w", err)
		}
	}
	c.sess = s
	return s, nil
}

func (c *Client) fresh(s *session, stale string) bool {
	return s != nil && s.Token != "" && s.Token != stale && c.now().Add(renewBeforeEnd).Before(s.Expires)
}

func (c *Client) fromSeed() (*session, error) {
	cl, err := parseClaims(c.seed)
	if err != nil {
		return nil, fmt.Errorf("PLAUD_REFRESH_TOKEN: %w", err)
	}
	if cl.Workspace == "" {
		return nil, errors.New("PLAUD_REFRESH_TOKEN has no workspace in it: use the refresh token of a workspace")
	}
	return &session{
		APIBase: c.base, WorkspaceID: cl.Workspace, MemberID: cl.Member,
		RefreshToken: c.seed, RefreshExpires: cl.expires(), DeviceID: randomHex(8), Seed: c.seedHash(),
	}, nil
}

// renew exchanges the refresh token. A session from an email code can fall
// back to its user token.
func (c *Client) renew(ctx context.Context, s *session) error {
	if s.RefreshToken != "" {
		var d struct {
			Token   string `json:"workspace_token"`
			Refresh string `json:"refresh_token"`
		}
		err := c.bearer(ctx, s.APIBase, http.MethodPost, "/user-app/auth/workspace/refresh/"+url.PathEscape(s.WorkspaceID),
			s.RefreshToken, s, struct{}{}, &d)
		if err == nil && d.Token != "" {
			return s.accept(d.Token, d.Refresh)
		}
		if err == nil {
			err = errors.New("no token in the answer")
		}
		if s.UserToken == "" {
			return fmt.Errorf("Plaud did not renew the session, sign in again: %w", err)
		}
	}
	if s.UserToken == "" {
		return errNoSession
	}
	if err := c.mint(ctx, s); err != nil {
		if s.UserRefreshToken == "" {
			return fmt.Errorf("Plaud did not renew the session, sign in again: %w", err)
		}
		var d loginAnswer
		if rerr := c.bearer(ctx, s.APIBase, http.MethodPost, "/auth/refresh-user-token", s.UserRefreshToken, nil, struct{}{}, &d); rerr != nil {
			return fmt.Errorf("Plaud did not renew the session, sign in again: %w", rerr)
		}
		if d.Access == "" {
			return errors.New("Plaud did not renew the session, sign in again")
		}
		s.UserToken = d.Access
		if d.Refresh != "" {
			s.UserRefreshToken = d.Refresh
		}
		return c.mint(ctx, s)
	}
	return nil
}

// mint turns the user token into a workspace token.
func (c *Client) mint(ctx context.Context, s *session) error {
	var d struct {
		Token   string `json:"workspace_token"`
		Refresh string `json:"refresh_token"`
	}
	if err := c.bearer(ctx, s.APIBase, http.MethodPost, "/user-app/auth/workspace/token/"+url.PathEscape(s.WorkspaceID),
		s.UserToken, nil, struct{}{}, &d); err != nil {
		return err
	}
	if d.Token == "" {
		return errors.New("Plaud returned no workspace token")
	}
	return s.accept(d.Token, d.Refresh)
}

func (s *session) accept(token, refresh string) error {
	cl, err := parseClaims(token)
	if err != nil {
		return err
	}
	s.Token, s.Expires = token, cl.expires()
	if cl.Member != "" {
		s.MemberID = cl.Member
	}
	if refresh != "" {
		s.RefreshToken = refresh
		if rc, err := parseClaims(refresh); err == nil {
			s.RefreshExpires = rc.expires()
		}
	}
	return nil
}

type loginAnswer struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
}

// sendCode asks Plaud to email a one-time code and returns the handle that
// verifyCode needs, along with the regional host that issued it.
func (c *Client) sendCode(ctx context.Context, email string) (base, handle string, err error) {
	base = c.loginBase
	for range 3 {
		var env struct {
			envelope
			Token string `json:"token"`
		}
		if err = c.raw(ctx, base, "/auth/otp-send-code", map[string]string{"username": email}, &env); err != nil {
			return "", "", err
		}
		if env.Status == statusRegion {
			var d struct {
				Domains struct {
					API string `json:"api"`
				} `json:"domains"`
			}
			if json.Unmarshal(env.Data, &d) != nil || d.Domains.API == "" {
				return "", "", errors.New("Plaud did not name the regional host")
			}
			base = d.Domains.API
			if !strings.Contains(base, "://") {
				base = "https://" + base
			}
			base = strings.TrimRight(base, "/")
			continue
		}
		if env.Status != 0 {
			return "", "", &apiError{HTTP: 200, Status: env.Status, Msg: env.Msg}
		}
		if env.Token == "" {
			var d struct {
				Token string `json:"token"`
			}
			json.Unmarshal(env.Data, &d)
			env.Token = d.Token
		}
		if env.Token == "" {
			return "", "", errors.New("Plaud did not start the sign-in")
		}
		return base, env.Token, nil
	}
	return "", "", errors.New("Plaud keeps redirecting between regions")
}

func (c *Client) verifyCode(ctx context.Context, base, handle, code string) error {
	var env struct {
		envelope
		loginAnswer
	}
	if err := c.raw(ctx, base, "/auth/otp-login", map[string]string{"code": code, "token": handle}, &env); err != nil {
		return err
	}
	if env.Status != 0 {
		return &apiError{HTTP: 200, Status: env.Status, Msg: env.Msg}
	}
	ans := env.loginAnswer
	if ans.Access == "" {
		json.Unmarshal(env.Data, &ans)
	}
	if ans.Access == "" {
		return errors.New("Plaud returned no token")
	}
	var list struct {
		Workspaces []struct {
			ID   string `json:"workspace_id"`
			Type string `json:"workspace_type"`
		} `json:"workspaces"`
	}
	if err := c.bearer(ctx, base, http.MethodGet, "/team-app/workspaces/list?need_personal_workspace=true", ans.Access, nil, nil, &list); err != nil {
		return err
	}
	if len(list.Workspaces) == 0 {
		return errors.New("this Plaud account has no workspace")
	}
	ws := list.Workspaces[0]
	for _, w := range list.Workspaces {
		if w.Type == "0" { // personal
			ws = w
			break
		}
	}
	s := &session{APIBase: base, WorkspaceID: ws.ID, UserToken: ans.Access, UserRefreshToken: ans.Refresh,
		DeviceID: randomHex(8), Seed: c.seedHash()}
	if err := c.mint(ctx, s); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	unlock, err := c.store.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := c.store.save(s); err != nil {
		return err
	}
	c.sess = s
	return nil
}

func (c *Client) logout() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	unlock, err := c.store.lock()
	if err != nil {
		return err
	}
	defer unlock()
	c.sess = nil
	return c.store.clear()
}

type envelope struct {
	Status int             `json:"status"`
	Msg    string          `json:"msg"`
	Data   json.RawMessage `json:"data"`
}

// raw posts without a token.
func (c *Client) raw(ctx context.Context, base, path string, body, out any) error {
	if err := c.checkHost(base); err != nil {
		return fmt.Errorf("refusing to sign in at %s: %w", base, err)
	}
	b, code, _, err := c.send(ctx, http.MethodPost, base+path, body, http.Header{})
	if err != nil {
		return err
	}
	if json.Unmarshal(b, out) != nil || code >= 400 {
		var env envelope
		json.Unmarshal(b, &env)
		return &apiError{HTTP: code, Status: env.Status, Msg: env.Msg}
	}
	return nil
}

// bearer sends one request with an explicit token and decodes data into out.
func (c *Client) bearer(ctx context.Context, base, method, path, token string, s *session, body, out any) error {
	_, err := c.bearerRetry(ctx, base, method, path, token, s, body, out)
	return err
}

func (c *Client) bearerRetry(ctx context.Context, base, method, path, token string, s *session, body, out any) (time.Duration, error) {
	if err := c.checkHost(base); err != nil {
		return 0, fmt.Errorf("refusing to send the session to %s: %w", base, err)
	}
	h := http.Header{
		"Authorization":   {"Bearer " + token},
		"App-Platform":    {"web"},
		"Edit-From":       {"web"},
		"App-Language":    {"en"},
		"X-Timezone-Iana": {c.timezone},
	}
	if s != nil {
		h.Set("X-Scope-Type", "workspace")
		h.Set("X-Scope-Id", s.WorkspaceID)
		h.Set("X-Device-Id", s.DeviceID)
	}
	b, code, hdr, err := c.send(ctx, method, base+path, body, h)
	if err != nil {
		return 0, err
	}
	after := time.Duration(0)
	if n, err := strconv.Atoi(hdr.Get("Retry-After")); err == nil && n > 0 {
		after = time.Duration(min(n, 30)) * time.Second
	}
	var env envelope
	jerr := json.Unmarshal(b, &env)
	if code >= 300 || (jerr == nil && env.Status != 0) {
		return after, &apiError{HTTP: code, Status: env.Status, Msg: env.Msg}
	}
	if jerr != nil {
		return 0, errors.New("Plaud sent an answer that is not JSON")
	}
	if out == nil {
		return 0, nil
	}
	data := []byte(env.Data)
	if len(data) == 0 {
		data = b // some endpoints put their fields next to status
	}
	if err := json.Unmarshal(data, out); err != nil {
		return 0, fmt.Errorf("unexpected answer from Plaud: %w", err)
	}
	return 0, nil
}

func (c *Client) send(ctx context.Context, method, addr string, body any, h http.Header) ([]byte, int, http.Header, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, addr, rd)
	if err != nil {
		return nil, 0, nil, err
	}
	req.Header = h
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (plaud-mcp)")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, nil, scrub(err)
	}
	defer resp.Body.Close()
	b, err := readLimited(resp.Body, maxResponse)
	return b, resp.StatusCode, resp.Header, err
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = fmt.Errorf("answer is larger than %d MiB", limit>>20)
	}
	return b, err
}

// scrub drops the URL from transport errors: signed links carry secrets.
func scrub(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("request failed: %w", ue.Err)
	}
	return err
}

// call runs one API request in the workspace. Reads are retried after network
// trouble, 429 and 5xx; writes are not, so nothing happens twice. A rejected
// token is renewed once, which is safe because the request was not accepted.
func (c *Client) call(ctx context.Context, method, path string, body, out any) error {
	s, err := c.current(ctx, "")
	if err != nil {
		return err
	}
	renewed := false
	for attempt := 0; ; attempt++ {
		after, err := c.bearerRetry(ctx, s.APIBase, method, path, s.Token, s, body, out)
		if err == nil {
			return nil
		}
		var ae *apiError
		isAPI := errors.As(err, &ae)
		if isAPI && ae.HTTP == http.StatusUnauthorized && !renewed {
			renewed = true
			if s, err = c.current(ctx, s.Token); err != nil {
				return err
			}
			continue
		}
		retry := method == http.MethodGet && attempt < 3 && ctx.Err() == nil &&
			(!isAPI || ae.HTTP == http.StatusTooManyRequests || ae.HTTP >= 500)
		if !retry {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(max(after, c.backoff<<attempt)):
		}
	}
}

func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	return c.call(ctx, http.MethodGet, path, nil, out)
}

func (c *Client) post(ctx context.Context, path string, body, out any) error {
	return c.call(ctx, http.MethodPost, path, body, out)
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// uuidv7 builds a version 7 UUID whose timestamp is t. Plaud derives a
// recording's id from its start time this way.
func uuidv7(t time.Time) string {
	var b [16]byte
	rand.Read(b[:])
	ms := t.UnixMilli()
	for i := range 6 {
		b[i] = byte(ms >> (40 - 8*i))
	}
	b[6] = b[6]&0x0f | 0x70
	b[8] = b[8]&0x3f | 0x80
	return hex.EncodeToString(b[:])
}

func dashed(id string) string {
	return id[:8] + "-" + id[8:12] + "-" + id[12:16] + "-" + id[16:20] + "-" + id[20:]
}
