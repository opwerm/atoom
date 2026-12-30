package openbao

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The bounds of what the client reads.
const (
	// maxAnswer is the largest answer of OpenBao that is read: a key with many versions is the largest there is.
	maxAnswer = 1 << 20
	// maxSecretFile is the largest token or JWT file.
	maxSecretFile = 16 << 10
)

// client calls OpenBao's HTTP API. It holds no key and no value: a token of a login is all it keeps.
type client struct {
	http    *http.Client
	base    string // scheme://host/v1/
	timeout time.Duration

	tokenFile                string
	jwtFile, authMount, role string

	now func() time.Time // the clock; a test sets it

	// mu guards the token of a login and its end. It is never held across a request.
	mu    sync.Mutex
	token string
	began time.Time     // when the login of the token was sent
	life  time.Duration // how long after it the token is used; 0: the token has no end
}

// usable says whether a token that a login sent at began got is still used. Its age is the longer one of two clocks: the monotonic
// one stands still while a process is frozen (AWS Lambda, between two calls), and the wall clock can be set back, which ends the token
// when it then reads before the login. Round(0) takes the monotonic reading off a time.
func usable(now, began time.Time, life time.Duration) bool {
	if life == 0 {
		return true
	}
	wall := now.Round(0).Sub(began.Round(0))
	return wall >= 0 && max(wall, now.Sub(began)) < life
}

// reply is the part of an answer of OpenBao that the driver reads.
type reply struct {
	RequestID string          `json:"request_id"`
	Data      json.RawMessage `json:"data"`
	Warnings  []string        `json:"warnings"`
	Auth      *struct {
		ClientToken   string `json:"client_token"`
		LeaseDuration int64  `json:"lease_duration"`
	} `json:"auth"`
}

// statusError is an answer of OpenBao with a status that is not a success. Its texts decide a refusal and go nowhere else: they can name a
// path.
type statusError struct {
	status int
	texts  []string
}

func (e *statusError) Error() string { return "openbao: status " + strconv.Itoa(e.status) }

// says says whether a text of the answer holds s.
func (e *statusError) says(s string) bool {
	for _, t := range e.texts {
		if strings.Contains(t, s) {
			return true
		}
	}
	return false
}

// The errors of a request that are not an answer of OpenBao.
var (
	errTransport = errors.New("openbao: the server cannot be reached")
	errAnswer    = errors.New("openbao: the answer is not one of the Transit API")
	errSecret    = errors.New("openbao: the token or JWT file cannot be read, or does not hold one line")
	errLogin     = errors.New("openbao: the login was refused")
	// errIgnored is an answer of a server that did not know a parameter it was sent. A server that ignores the associated data would make a
	// blob that is bound to no context, so such an answer is never used.
	errIgnored = errors.New("openbao: the server ignored a parameter of the request: it is too old for this driver")
)

// readSecret reads a token of one line from a file. Its errors name neither the path nor a byte of the file.
func readSecret(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // a configured file
	if err != nil {
		return "", errSecret
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxSecretFile+1))
	defer clear(b)
	if err != nil || len(b) > maxSecretFile {
		return "", errSecret
	}
	s := strings.TrimRight(string(b), "\r\n")
	// Visible ASCII: it goes into a header.
	if s == "" || strings.ContainsFunc(s, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return "", errSecret
	}
	return s, nil
}

// signIn is the token of the next request: the one of the file, read now, or the one of a login, made when there is none or it is near
// its end.
func (c *client) signIn(ctx context.Context) (string, error) {
	if c.tokenFile != "" {
		return readSecret(c.tokenFile)
	}
	c.mu.Lock()
	token, began, life := c.token, c.began, c.life
	c.mu.Unlock()
	if token != "" && usable(c.now(), began, life) {
		return token, nil
	}
	jwt, err := readSecret(c.jwtFile)
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(map[string]string{"role": c.role, "jwt": jwt})
	if err != nil {
		return "", errLogin
	}
	defer clear(body)
	began = c.now()
	res, err := c.send(ctx, http.MethodPost, "auth/"+c.authMount+"/login", "", body)
	var status *statusError
	switch {
	case errors.As(err, &status) && (status.status == http.StatusBadRequest || status.status == http.StatusForbidden):
		return "", errLogin
	case err != nil:
		return "", err
	case res.Auth == nil || res.Auth.ClientToken == "":
		return "", errAnswer
	}
	life = 0
	if d := res.Auth.LeaseDuration; d > 0 {
		// A new login after two thirds of the lease, so that a request never carries a token that ends on the way.
		life = time.Duration(min(d, 1<<30)) * time.Second * 2 / 3
	}
	c.mu.Lock()
	c.token, c.began, c.life = res.Auth.ClientToken, began, life
	c.mu.Unlock()
	return res.Auth.ClientToken, nil
}

// call signs in and sends one request.
func (c *client) call(ctx context.Context, method, path string, body []byte) (*reply, error) {
	token, err := c.signIn(ctx)
	if err != nil {
		return nil, err
	}
	res, err := c.send(ctx, method, path, token, body)
	var status *statusError
	if c.jwtFile != "" && errors.As(err, &status) && status.status == http.StatusForbidden {
		// The token may be revoked: the next call logs in again. This one is refused, as a policy that denies it would refuse it again.
		c.mu.Lock()
		if c.token == token {
			c.token = ""
		}
		c.mu.Unlock()
	}
	return res, err
}

// send sends one request, bounded in time, and reads its answer, bounded in size.
func (c *client) send(ctx context.Context, method, path, token string, body []byte) (*reply, error) {
	rctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(rctx, method, c.base+path, r)
	if err != nil {
		return nil, errTransport
	}
	req.Header.Set("X-Vault-Request", "true")
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, ended(ctx)
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	defer clear(raw)
	switch {
	case err != nil:
		return nil, ended(ctx)
	case len(raw) > maxAnswer:
		return nil, errAnswer
	}
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusNoContent {
		var e struct {
			Errors []string `json:"errors"`
		}
		_ = json.Unmarshal(raw, &e) // an answer that is not OpenBao's, as of a proxy, has no texts
		return nil, &statusError{status: res.StatusCode, texts: e.Errors}
	}
	out := &reply{}
	if err := json.Unmarshal(raw, out); err != nil {
		return nil, errAnswer
	}
	for _, w := range out.Warnings {
		if strings.Contains(w, "unrecognized parameters") {
			clear(out.Data)
			return nil, errIgnored
		}
	}
	return out, nil
}

// ended is the error of a request that got no answer: the caller's context when that ended, else the server that cannot be reached, a
// request that took too long among them.
func ended(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errTransport
}
