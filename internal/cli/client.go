package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
)

const deviceClient = "worktrail-cli"
const deviceGrant = "urn:ietf:params:oauth:grant-type:device_code"
const maxResponseBytes = 4 << 20

type token struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	TokenType    string    `json:"token_type"`
	ExpiresIn    int64     `json:"expires_in"`
	AgentID      string    `json:"agent_id"`
	AgentName    string    `json:"agent_name"`
	ExpiresAt    time.Time `json:"expires_at"`
}

type deviceCode struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int64  `json:"expires_in"`
	Interval        int64  `json:"interval"`
}

type client struct {
	profile
	db    *sql.DB
	http  *http.Client
	token string
}

func newHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 8 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func serverURL(value string) (string, error) {
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || (u.EscapedPath() != "" && u.EscapedPath() != "/") {
		return "", errors.New("server must be an origin such as https://worktrail.example.org")
	}
	if u.Scheme == "http" {
		host := strings.ToLower(u.Hostname())
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", errors.New("server must use HTTPS outside loopback")
		}
	} else if u.Scheme != "https" {
		return "", errors.New("server must use HTTPS outside loopback")
	}
	return u.Scheme + "://" + strings.ToLower(u.Host), nil
}

type requestError struct {
	status  int
	message string
	current json.RawMessage
	cause   error
}

func (e *requestError) Error() string {
	if e.status == 0 {
		return e.message
	}
	return fmt.Sprintf("server returned HTTP %d: %s", e.status, e.message)
}

func (e *requestError) Unwrap() error { return e.cause }

func (e *requestError) retryable() bool {
	switch e.status {
	case 0, http.StatusUnauthorized, http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
		return true
	default:
		return e.status >= 500 || e.status >= 200 && e.status < 300
	}
}

func safeMessage(s string) string {
	var b strings.Builder
	for _, r := range s {
		if b.Len() >= 500 {
			break
		}
		if unicode.IsPrint(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func (c *client) request(ctx context.Context, method, endpoint, contentType, access string, body io.Reader) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.Server+endpoint, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")
	if access != "" {
		req.Header.Set("Authorization", "Bearer "+access)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, &requestError{message: "could not reach the server", cause: err}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(data) > maxResponseBytes {
		return nil, &requestError{status: resp.StatusCode, message: "could not read the server response", cause: err}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var payload struct {
			Error   string          `json:"error"`
			Current json.RawMessage `json:"current"`
		}
		message := http.StatusText(resp.StatusCode)
		if json.Unmarshal(data, &payload) == nil {
			if detail := safeMessage(payload.Error); detail != "" {
				message = detail
			}
		}
		return nil, &requestError{status: resp.StatusCode, message: message, current: payload.Current}
	}
	if resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	if !json.Valid(data) {
		return nil, &requestError{status: resp.StatusCode, message: "invalid JSON response"}
	}
	return data, nil
}

func (c *client) invoke(ctx context.Context, access, name string, arguments json.RawMessage) (json.RawMessage, error) {
	body, err := json.Marshal(struct {
		Workspace string          `json:"workspace"`
		Arguments json.RawMessage `json:"arguments"`
	}{c.Workspace, arguments})
	if err != nil {
		return nil, err
	}
	result, err := c.request(ctx, http.MethodPost, "/v1/tools/"+name, "application/json", access, bytes.NewReader(body))
	if err == nil && len(result) == 0 {
		return nil, &requestError{status: http.StatusNoContent, message: "missing tool result"}
	}
	return result, err
}

func (c *client) oauth(ctx context.Context, endpoint string, form url.Values, dst any) error {
	form.Set("client_id", deviceClient)
	form.Set("resource", c.Server+"/mcp")
	data, err := c.request(ctx, http.MethodPost, endpoint, "application/x-www-form-urlencoded", "", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	if json.Unmarshal(data, dst) != nil {
		return errors.New("invalid OAuth response")
	}
	return nil
}

func (t *token) validate() error {
	if t.AccessToken == "" || t.RefreshToken == "" || t.AgentID == "" ||
		!strings.EqualFold(t.TokenType, "bearer") || t.ExpiresIn < 1 || t.ExpiresIn > 7*24*3600 {
		return errors.New("invalid OAuth token response")
	}
	t.ExpiresAt = time.Now().Add(time.Duration(t.ExpiresIn) * time.Second)
	return nil
}

// Match equivalent origins without changing the configured URL used to key
// local credentials and pending writes.
func sameServerOrigin(server string, target *url.URL) bool {
	configured, err := url.Parse(server)
	return err == nil && configured.Scheme == target.Scheme && !strings.HasSuffix(target.Host, ":") &&
		strings.EqualFold(configured.Hostname(), target.Hostname()) &&
		effectivePort(configured) == effectivePort(target)
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return strings.TrimLeft(port, "0")
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

func (c *client) login(ctx context.Context, scope, agent string, out io.Writer) error {
	var code deviceCode
	err := c.oauth(ctx, "/device_authorization", url.Values{
		"scope": {scope}, "workspace": {c.Workspace}, "agent_name": {agent},
	}, &code)
	if err != nil {
		return err
	}
	verification, err := url.Parse(code.VerificationURI)
	if err != nil || verification.User != nil ||
		!sameServerOrigin(c.Server, verification) ||
		code.DeviceCode == "" || code.UserCode == "" || code.ExpiresIn < 1 || code.ExpiresIn > 3600 {
		return errors.New("invalid device authorization response")
	}
	interval := 5 * time.Second
	if code.Interval > 0 && code.Interval <= 3600 {
		interval = time.Duration(code.Interval) * time.Second
	}
	if _, err := fmt.Fprintf(out, "Open %s and enter code %s.\n", verification.String(), safeMessage(code.UserCode)); err != nil {
		return err
	}
	pollCtx, cancel := context.WithTimeout(ctx, time.Duration(code.ExpiresIn)*time.Second)
	defer cancel()
	for {
		timer := time.NewTimer(interval)
		select {
		case <-pollCtx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("device code expired, run login again")
		case <-timer.C:
		}
		var result token
		err := c.oauth(pollCtx, "/token", url.Values{
			"grant_type": {deviceGrant}, "device_code": {code.DeviceCode},
		}, &result)
		if err == nil {
			if err := result.validate(); err != nil {
				return err
			}
			if err := withWrite(ctx, c.db, func(_ *sql.Tx) error { return c.writeToken(result) }); err != nil {
				return fmt.Errorf("save credentials: %w", err)
			}
			_, err = fmt.Fprintf(out, "Signed in as %s.\n", safeMessage(result.AgentName))
			return err
		}
		var remote *requestError
		if !errors.As(err, &remote) {
			return err
		}
		switch remote.message {
		case "authorization_pending":
		case "slow_down":
			interval += 5 * time.Second
		default:
			if remote.status == 0 && pollCtx.Err() == nil {
				interval *= 2
				continue
			}
			return err
		}
	}
}

func (c *client) credentials() (token, error) {
	if c.token != "" {
		key := sha256.Sum256([]byte(c.token))
		return token{AccessToken: c.token, AgentID: fmt.Sprintf("token:%x", key)}, nil
	}
	return c.readToken()
}

func (c *client) refresh(ctx context.Context, used token) (token, error) {
	if c.token != "" {
		return token{}, errors.New("WORKTRAIL_TOKEN was rejected")
	}
	var result token
	err := withWrite(ctx, c.db, func(_ *sql.Tx) error {
		current, err := c.readToken()
		if err != nil {
			return err
		}
		if current.AgentID != used.AgentID {
			return errors.New("active agent changed, try the command again")
		}
		if current.AccessToken != used.AccessToken {
			result = current
			return nil
		}
		if current.RefreshToken == "" {
			return errors.New("sign in again with worktrail login --device")
		}
		if err := c.oauth(ctx, "/token", url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {current.RefreshToken},
		}, &result); err != nil {
			return err
		}
		if err := result.validate(); err != nil {
			return err
		}
		if result.AgentID != current.AgentID {
			return errors.New("refresh returned a different agent")
		}
		return c.writeToken(result)
	})
	if err != nil {
		return token{}, fmt.Errorf("refresh credentials: %w", err)
	}
	return result, nil
}

func isStatus(err error, status int) bool {
	var remote *requestError
	return errors.As(err, &remote) && remote.status == status
}

func (c *client) readTool(ctx context.Context, t token, name string, arguments json.RawMessage) (json.RawMessage, error) {
	response, err := c.invoke(ctx, t.AccessToken, name, arguments)
	if !isStatus(err, http.StatusUnauthorized) {
		return response, err
	}
	t, err = c.refresh(ctx, t)
	if err != nil {
		return nil, err
	}
	return c.invoke(ctx, t.AccessToken, name, arguments)
}

func (c *client) manageAgents(ctx context.Context, t token, id string, out io.Writer) error {
	method, endpoint := http.MethodGet, "/v1/agents"
	if id != "" {
		method = http.MethodDelete
		endpoint += "/" + url.PathEscape(id)
	}
	endpoint += "?" + url.Values{"workspace": {c.Workspace}}.Encode()
	response, err := c.request(ctx, method, endpoint, "", t.AccessToken, nil)
	if isStatus(err, http.StatusUnauthorized) {
		t, err = c.refresh(ctx, t)
		if err != nil {
			return err
		}
		response, err = c.request(ctx, method, endpoint, "", t.AccessToken, nil)
	}
	if err != nil {
		return err
	}
	if id == "" {
		return printJSON(out, response)
	}
	return printJSON(out, map[string]string{"id": id, "status": "revoked"})
}

func scopeDefault() string {
	return "state:read state:write handoff:send handoff:receive"
}
