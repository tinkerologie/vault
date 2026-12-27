package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Google endpoints. They are fixed, so a Destination's settings cannot send its
// secrets anywhere else.
const (
	gdriveAPI       = "https://www.googleapis.com/drive/v3"
	gdriveUploadAPI = "https://www.googleapis.com/upload/drive/v3"
	gdriveTokenURL  = "https://oauth2.googleapis.com/token" // #nosec G101 -- a public endpoint
	gdriveDeviceURL = "https://oauth2.googleapis.com/device/code"
	// gdriveScope reaches only the files that this OAuth client created. It is
	// also one of the few Drive scopes that the device sign-in supports.
	gdriveScope = "https://www.googleapis.com/auth/drive.file"

	gdriveMaxAttempts = 6
	gdriveMaxJSON     = 16 << 20
)

// Vault's own Google OAuth client, set by release builds (-ldflags -X) and never
// committed. The secret of such a client is no secret to Google either, because
// every installation holds it (ADR 0022). A build without it still works with a
// client of the user.
var (
	gdriveClientID     string
	gdriveClientSecret string
)

// GDriveBuiltInClient reports whether this build can sign in to Google without a
// client of the user.
func GDriveBuiltInClient() bool { return gdriveClientID != "" && gdriveClientSecret != "" }

// client returns the OAuth client to use: the user's own, or else Vault's.
func (c GDriveConfig) client() (id, secret string, err error) {
	id, secret = strings.TrimSpace(c.ClientID), strings.TrimSpace(c.ClientSecret)
	switch {
	case id != "" && secret != "":
		return id, secret, nil
	case id != "" || secret != "":
		return "", "", errors.New("google drive: client_id and client_secret must both be set or both be empty")
	case !GDriveBuiltInClient():
		return "", "", errors.New("google drive: this build of Vault has no Google sign-in of its own; enter the client_id and client_secret of your own Google OAuth client")
	}
	return gdriveClientID, gdriveClientSecret, nil
}

// CheckClient reports why the config names no usable OAuth client, without
// asking Google.
func (c GDriveConfig) CheckClient() error {
	_, _, err := c.client()
	return err
}

// gdriveHTTPClient is shared so that adapters reuse connections. It has no
// total timeout, because a download can take hours.
var gdriveHTTPClient = sync.OnceValue(func() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 5 * time.Minute
	tr.MaxIdleConnsPerHost = 16
	return &http.Client{Transport: tr}
})

// errGDriveReconnect reports a sign-in that Google no longer accepts.
var errGDriveReconnect = errors.New("google drive: access has expired or was revoked; reconnect this destination to Google. If this happens every 7 days, set the publishing status of your Google OAuth app to \"In production\"")

// gdriveError is an error answer of the Drive API.
type gdriveError struct {
	code    int
	reason  string
	message string
}

func (e *gdriveError) Error() string {
	switch e.reason {
	case "storageQuotaExceeded":
		return "google drive: the Google storage is full; free some space or lower the retention"
	case "accessNotConfigured":
		return "google drive: the Google Drive API is not enabled in your Google Cloud project: " + e.message
	}
	return fmt.Sprintf("google drive: %s (HTTP %d %s)", e.message, e.code, e.reason)
}

// Is lets IsNotExist and IsNoSpace recognise the answer.
func (e *gdriveError) Is(target error) bool {
	return target == fs.ErrNotExist && e.code == http.StatusNotFound ||
		target == syscall.ENOSPC && e.reason == "storageQuotaExceeded"
}

func (e *gdriveError) rateLimited() bool {
	return e.code == http.StatusTooManyRequests || e.reason == "rateLimitExceeded" || e.reason == "userRateLimitExceeded"
}

// gdriveResponseError reads an error answer. One that can pass is marked as
// retryable.
func gdriveResponseError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var answer struct {
		Error struct {
			Message string `json:"message"`
			Errors  []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &answer) // a proxy can answer with HTML
	e := &gdriveError{code: resp.StatusCode, message: answer.Error.Message}
	if len(answer.Error.Errors) > 0 {
		e.reason = answer.Error.Errors[0].Reason
	}
	if e.message == "" {
		e.message = http.StatusText(resp.StatusCode)
	}
	if e.rateLimited() || e.code == http.StatusRequestTimeout || e.code >= 500 {
		return &retryableError{e}
	}
	return e
}

// gdriveTransportError drops the URL from an HTTP client error: that of an
// upload session lets anyone write to it.
func gdriveTransportError(err error) error {
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		err = urlErr.Err
	}
	return fmt.Errorf("google drive: %w", err)
}

// gdriveNetError is gdriveTransportError, marked as retryable unless ctx has
// ended. Every way a connection can break counts, such as an HTTP/2 stream that
// Google resets, which classify does not know.
func gdriveNetError(ctx context.Context, err error) error {
	err = gdriveTransportError(err)
	if ctx.Err() != nil {
		return err
	}
	return &retryableError{err}
}

// gdriveBody marks a download that breaks off as retryable, so that the reader
// above it resumes.
type gdriveBody struct {
	io.ReadCloser
	ctx context.Context
}

func (b gdriveBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		err = gdriveNetError(b.ctx, err)
	}
	return n, err
}

// gdriveOAuthPost sends form to a Google sign-in endpoint and decodes the
// answer. code is Google's error code, "" on success.
func gdriveOAuthPost(ctx context.Context, client *http.Client, endpoint string, form url.Values, out any) (code string, err error) {
	if client == nil {
		client = gdriveHTTPClient()
	}
	parent := ctx // a timeout of this request alone can be retried
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return "", gdriveNetError(parent, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", gdriveNetError(parent, err)
	}
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(body, out); err != nil {
			return "", fmt.Errorf("google sign-in: unexpected answer: %w", err)
		}
		return "", nil
	}
	var answer struct {
		Error       string `json:"error"`
		ErrorCode   string `json:"error_code"` // the device endpoint's rate limit
		Description string `json:"error_description"`
	}
	_ = json.Unmarshal(body, &answer)
	if answer.Error == "" {
		answer.Error = answer.ErrorCode
	}
	err = fmt.Errorf("google sign-in: %s (HTTP %d %s)", answer.Description, resp.StatusCode, answer.Error)
	switch {
	case resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests:
		err = &retryableError{err}
	case answer.Error == "invalid_client" || answer.Error == "unauthorized_client":
		err = errors.New("google sign-in: Google does not accept this client ID and secret. Check both, and that the client type is \"TVs and Limited Input devices\"")
	}
	return answer.Error, err
}

// GDriveDeviceAuth is a started sign-in: the user enters UserCode at
// VerificationURL on any device.
type GDriveDeviceAuth struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURL string `json:"verification_url"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

// The states of a sign-in.
const (
	GDriveAuthPending   = "pending"
	GDriveAuthSlowDown  = "slow_down"
	GDriveAuthDenied    = "denied"
	GDriveAuthExpired   = "expired"
	GDriveAuthConnected = "connected"
)

// StartGDriveAuth starts a sign-in to Google Drive. A nil client uses the
// default one.
func StartGDriveAuth(ctx context.Context, client *http.Client, cfg GDriveConfig) (GDriveDeviceAuth, error) {
	clientID, _, err := cfg.client()
	if err != nil {
		return GDriveDeviceAuth{}, err
	}
	var auth GDriveDeviceAuth
	_, err = gdriveOAuthPost(ctx, client, gdriveDeviceURL, url.Values{
		"client_id": {clientID}, "scope": {gdriveScope},
	}, &auth)
	if err != nil {
		return GDriveDeviceAuth{}, err
	}
	if auth.DeviceCode == "" || auth.UserCode == "" || !strings.HasPrefix(auth.VerificationURL, "https://") {
		return GDriveDeviceAuth{}, errors.New("google sign-in: unexpected answer")
	}
	auth.Interval = max(auth.Interval, 5) // Google's default
	return auth, nil
}

// PollGDriveAuth asks once whether the user has finished a sign-in. The refresh
// token is set only when the state is GDriveAuthConnected.
func PollGDriveAuth(ctx context.Context, client *http.Client, cfg GDriveConfig, deviceCode string) (state, refreshToken string, err error) {
	clientID, clientSecret, err := cfg.client()
	if err != nil {
		return "", "", err
	}
	var token struct {
		RefreshToken string `json:"refresh_token"`
		Scope        string `json:"scope"`
	}
	code, err := gdriveOAuthPost(ctx, client, gdriveTokenURL, url.Values{
		"client_id": {clientID}, "client_secret": {clientSecret},
		"device_code": {deviceCode}, "grant_type": {"urn:ietf:params:oauth:grant-type:device_code"},
	}, &token)
	switch code {
	case "authorization_pending":
		return GDriveAuthPending, "", nil
	case "slow_down":
		return GDriveAuthSlowDown, "", nil
	case "access_denied":
		return GDriveAuthDenied, "", nil
	case "expired_token", "invalid_grant":
		return GDriveAuthExpired, "", nil
	}
	if err != nil {
		return "", "", err
	}
	if token.RefreshToken == "" {
		return "", "", errors.New("google sign-in: Google sent no refresh token")
	}
	if token.Scope != "" && !strings.Contains(token.Scope, gdriveScope) {
		return "", "", errors.New("google sign-in: access to Google Drive was not granted")
	}
	return GDriveAuthConnected, token.RefreshToken, nil
}

// accessToken returns a valid access token. stale is one that Google has just
// refused.
func (g *GDriveAdapter) accessToken(ctx context.Context, stale string) (string, error) {
	g.tokenMu.Lock()
	defer g.tokenMu.Unlock()
	if g.token != "" && g.token != stale && time.Now().Before(g.tokenExpiry) {
		return g.token, nil
	}
	var token struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	code, err := gdriveOAuthPost(ctx, g.client, gdriveTokenURL, url.Values{
		"client_id": {g.config.ClientID}, "client_secret": {g.config.ClientSecret},
		"refresh_token": {g.config.RefreshToken}, "grant_type": {"refresh_token"},
	}, &token)
	if code == "invalid_grant" {
		return "", errGDriveReconnect
	}
	if err != nil {
		return "", err
	}
	if token.AccessToken == "" {
		return "", errors.New("google sign-in: Google sent no access token")
	}
	g.token = token.AccessToken
	g.tokenExpiry = time.Now().Add(time.Duration(token.ExpiresIn)*time.Second - time.Minute)
	return g.token, nil
}

// do sends an authorized request and returns a 2xx answer, whose body the
// caller closes. It waits out a rate limit, because the quotas are per minute
// and the retry middleware gives up sooner. The other transient failures are
// left to that middleware.
func (g *GDriveAdapter) do(ctx context.Context, method, target string, header http.Header, body []byte) (*http.Response, error) {
	stale := ""
	for attempt := 1; ; attempt++ {
		token, err := g.accessToken(ctx, stale)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		for k, v := range header {
			req.Header[k] = v
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := g.client.Do(req)
		if err != nil {
			return nil, gdriveNetError(ctx, err)
		}
		if resp.StatusCode/100 == 2 {
			return resp, nil
		}
		err = gdriveResponseError(resp)
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && stale == "" {
			stale = token
			continue
		}
		answer, ok := errors.AsType[*gdriveError](err)
		if !ok || !answer.rateLimited() || attempt >= gdriveMaxAttempts {
			return nil, err
		}
		if err := g.wait(ctx, attempt); err != nil {
			return nil, err
		}
	}
}

// wait sleeps before attempt+1, until ctx ends.
func (g *GDriveAdapter) wait(ctx context.Context, attempt int) error {
	timer := time.NewTimer(g.backoff(attempt))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// call sends a metadata request. in and out may be nil.
func (g *GDriveAdapter) call(ctx context.Context, method, target string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	var body []byte
	header := http.Header{}
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
		header.Set("Content-Type", "application/json; charset=UTF-8")
	}
	resp, err := g.do(ctx, method, target, header, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, gdriveMaxJSON)).Decode(out); err != nil {
		return gdriveNetError(ctx, fmt.Errorf("read answer: %w", err))
	}
	return nil
}
