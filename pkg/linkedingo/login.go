// mautrix-linkedin - A Matrix-LinkedIn puppeting bridge.
// Copyright (C) 2026 Nick Mills-Barrett
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package linkedingo

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"go.mau.fi/util/exerrors"
)

type PasswordLoginErrorKind string

const (
	PasswordLoginUnavailable  PasswordLoginErrorKind = "unavailable"
	PasswordLoginRateLimited  PasswordLoginErrorKind = "rate_limited"
	PasswordLoginBlocked      PasswordLoginErrorKind = "blocked"
	PasswordLoginUnsupported  PasswordLoginErrorKind = "unsupported_bootstrap"
	PasswordLoginRejected     PasswordLoginErrorKind = "rejected"
	PasswordLoginChallenge    PasswordLoginErrorKind = "challenge"
	PasswordLoginBadResponse  PasswordLoginErrorKind = "bad_response"
	PasswordLoginRegionLocked PasswordLoginErrorKind = "region_locked"
)

type PasswordLoginError struct {
	Kind       PasswordLoginErrorKind
	Stage      string
	Status     int
	checkpoint *PasswordCheckpoint
}

func (e *PasswordLoginError) Checkpoint() *PasswordCheckpoint {
	return e.checkpoint
}

func (e *PasswordLoginError) Error() string {
	return fmt.Sprintf("LinkedIn password login: %s at %s (HTTP %d)", e.Kind, e.Stage, e.Status)
}

type PasswordLoginSession struct {
	Cookies        *StringCookieJar
	BrowserHeaders http.Header
}

type PasswordLoginClient struct {
	LogRedactedLoginResponses bool

	http    *http.Client
	jar     *StringCookieJar
	headers http.Header
	baseURL string

	appChallengeCompletion map[string]any
	ssoField               *loginFieldValue
}

func NewPasswordLoginClient(client *http.Client) *PasswordLoginClient {
	if client == nil {
		client = &http.Client{Transport: http.DefaultTransport}
	}
	cloned := *client
	cloned.Timeout = 45 * time.Second
	jar := NewEmptyStringCookieJar()
	cloned.Jar = jar
	// Redirects are handled explicitly everywhere
	cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &PasswordLoginClient{
		http:    &cloned,
		jar:     jar,
		headers: defaultBrowserHeaders.Clone(),
		baseURL: "https://www.linkedin.com",
	}
}

const maxLoginResponseBytes = 8 << 20

func withoutURL(err error) error {
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		return urlErr.Err
	}
	return err
}

func (c *PasswordLoginClient) request(ctx context.Context, stage, method, path string, body []byte, headers http.Header) ([]byte, *http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bytes.NewReader(body))
	if err != nil {
		zerolog.Ctx(ctx).Err(withoutURL(err)).Str("stage", stage).Str("method", method).Msg("Failed to prepare request")
		return nil, nil, &PasswordLoginError{Kind: PasswordLoginUnavailable, Stage: stage}
	}
	req.Header = c.headers.Clone()
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	maps.Copy(req.Header, headers)
	started := time.Now()
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		zerolog.Ctx(ctx).Warn().Err(withoutURL(err)).Str("stage", stage).Str("method", method).Msg("Failed to send login request")
		return nil, nil, &PasswordLoginError{Kind: PasswordLoginUnavailable, Stage: stage}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxLoginResponseBytes+1))
	zerolog.Ctx(ctx).Debug().
		Str("stage", stage).
		Str("method", method).
		Int("status", resp.StatusCode).
		Int("response_bytes", len(data)).
		Dur("duration", time.Since(started)).
		Msg("LinkedIn native login request")
	c.logRedactedLoginResponse(ctx, stage, method, path, resp, data, err != nil)
	if ctx.Err() != nil {
		return nil, resp, ctx.Err()
	} else if err != nil || len(data) > maxLoginResponseBytes {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to read response")
		return nil, resp, &PasswordLoginError{Kind: PasswordLoginBadResponse, Stage: stage, Status: resp.StatusCode}
	}
	var kind PasswordLoginErrorKind
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		kind = PasswordLoginRateLimited
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == 999:
		kind = PasswordLoginBlocked
	case resp.StatusCode >= 500:
		kind = PasswordLoginUnavailable
	case resp.StatusCode >= 400:
		kind = PasswordLoginRejected
	}
	if kind != "" {
		return data, resp, &PasswordLoginError{Kind: kind, Stage: stage, Status: resp.StatusCode}
	}
	return data, resp, nil
}

func (c *PasswordLoginClient) bootstrap(ctx context.Context, authType string, requiredFields ...string) (*passwordLoginPage, http.Header, error) {
	path := "/login"
	for range 5 {
		data, resp, err := c.request(ctx, "bootstrap", http.MethodGet, path, nil, http.Header{
			"Accept": {"text/html,application/xhtml+xml"},
		})
		if err != nil {
			return nil, nil, err
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			location, err := resp.Location()
			if err != nil || !c.sameOrigin(location) {
				return nil, nil, &PasswordLoginError{Kind: PasswordLoginBlocked, Stage: "bootstrap", Status: resp.StatusCode}
			}
			if strings.HasPrefix(location.Path, "/checkpoint/") || location.Path == "/authwall" {
				return nil, nil, c.checkpointError(ctx, location, "bootstrap", resp.StatusCode)
			}
			if strings.HasPrefix(location.Path, "/zh-cn/customer/") {
				return nil, nil, &PasswordLoginError{Kind: PasswordLoginRegionLocked, Stage: "bootstrap", Status: resp.StatusCode}
			}
			path = location.RequestURI()
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return nil, nil, &PasswordLoginError{Kind: PasswordLoginBadResponse, Stage: "bootstrap", Status: resp.StatusCode}
		}
		page, err := parseLoginPage(data, authType, requiredFields...)
		if err != nil {
			return nil, nil, &PasswordLoginError{Kind: PasswordLoginUnsupported, Stage: "bootstrap", Status: resp.StatusCode}
		}
		return page, resp.Header, nil
	}
	return nil, nil, &PasswordLoginError{Kind: PasswordLoginBlocked, Stage: "bootstrap"}
}

func (c *PasswordLoginClient) sameOrigin(location *url.URL) bool {
	base, _ := url.Parse(c.baseURL)
	return location.Scheme == base.Scheme && location.Host == base.Host && location.User == nil
}

func (c *PasswordLoginClient) authenticate(ctx context.Context, authType string, requiredFields []string, build func(*passwordLoginPage) ([]byte, error)) (*PasswordLoginSession, error) {
	page, bootstrapHeaders, err := c.bootstrap(ctx, authType, requiredFields...)
	if err != nil {
		return nil, err
	}
	if c.jar.GetCookie(LinkedInCookieJSESSIONID) == "" {
		return nil, &PasswordLoginError{Kind: PasswordLoginUnsupported, Stage: "bootstrap_cookies"}
	}
	if screen := bootstrapHeaders.Get("X-Li-Leaf-Screen-Id"); strings.HasPrefix(screen, "com.linkedin.sdui.") {
		page.ScreenID = screen
	}
	body, err := build(page)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Str("auth_type", authType).Msg("Failed to prepare login submit request")
		return nil, &PasswordLoginError{Kind: PasswordLoginUnsupported, Stage: "request"}
	}
	return c.postAuthenticationForAuth(ctx, passwordAuthenticationRequest, body, bootstrapHeaders, "authenticate", "/login", authType != "AuthenticationType_PASSWORD")
}

func (c *PasswordLoginClient) Login(ctx context.Context, identifier, password string) (*PasswordLoginSession, error) {
	if strings.TrimSpace(identifier) == "" || password == "" {
		return nil, &PasswordLoginError{Kind: PasswordLoginRejected, Stage: "input"}
	}
	c.ssoField = nil
	return c.authenticate(ctx, "AuthenticationType_PASSWORD", []string{"identifier", "password"}, func(page *passwordLoginPage) ([]byte, error) {
		return page.request(identifier, password)
	})
}

func (c *PasswordLoginClient) LoginWithGoogle(ctx context.Context, idToken string) (*PasswordLoginSession, error) {
	idToken = strings.TrimSpace(idToken)
	if idToken == "" {
		return nil, &PasswordLoginError{Kind: PasswordLoginRejected, Stage: "input"}
	}
	c.ssoField = &loginFieldValue{name: "googleIdToken", value: idToken}
	return c.authenticate(ctx, "AuthenticationType_GOOGLE", []string{"googleIdToken", "googleSignInType"}, func(page *passwordLoginPage) ([]byte, error) {
		return page.googleRequest(idToken)
	})
}

func (c *PasswordLoginClient) LoginWithApple(ctx context.Context, authCode string) (*PasswordLoginSession, error) {
	authCode = strings.TrimSpace(authCode)
	if authCode == "" {
		return nil, &PasswordLoginError{Kind: PasswordLoginRejected, Stage: "input"}
	}
	c.ssoField = &loginFieldValue{name: "appleAuthorizationCode", value: authCode}
	return c.authenticate(ctx, "AuthenticationType_APPLE", []string{"appleAuthorizationCode"}, func(page *passwordLoginPage) ([]byte, error) {
		return page.appleRequest(authCode)
	})
}

func (c *PasswordLoginClient) rscHeaders(bootstrapHeaders http.Header, refererPath, pageKey string) http.Header {
	version := bootstrapHeaders.Get("X-Li-Application-Version")
	if version == "" {
		return nil
	}
	trackingID := bootstrapHeaders.Get("X-Li-Page-Instance-Tracking-Id")
	if trackingID == "" {
		id := uuid.New()
		trackingID = base64.StdEncoding.EncodeToString(id[:])
	}
	tracking := exerrors.Must(json.Marshal(map[string]any{
		"clientVersion":    version,
		"mpVersion":        version,
		"mpName":           "web",
		"osName":           "web",
		"deviceFormFactor": "DESKTOP",
		"displayDensity":   1,
		"displayWidth":     1920,
		"displayHeight":    1080,
	}))
	return http.Header{
		"Accept":                         {"*/*"},
		"Content-Type":                   {"application/json"},
		"Origin":                         {c.baseURL},
		"Referer":                        {c.baseURL + refererPath},
		"Csrf-Token":                     {strings.Trim(c.jar.GetCookie(LinkedInCookieJSESSIONID), `"`)},
		"X-Li-Rsc-Stream":                {"true"},
		"X-Li-Application-Version":       {version},
		"X-Li-Application-Instance":      {bootstrapHeaders.Get("X-Li-Application-Instance")},
		"X-Li-Page-Instance-Tracking-Id": {trackingID},
		"X-Li-Anchor-Page-Key":           {pageKey},
		"X-Li-Page-Instance":             {"urn:li:page:" + pageKey + ";" + trackingID},
		"X-Li-Track":                     {string(tracking)},
		"Sec-Fetch-Dest":                 {"empty"},
		"Sec-Fetch-Mode":                 {"cors"},
		"Sec-Fetch-Site":                 {"same-origin"},
	}
}

func (c *PasswordLoginClient) postAuthentication(ctx context.Context, requestID string, body []byte, bootstrapHeaders http.Header, stage, refererPath string) (*PasswordLoginSession, error) {
	return c.postAuthenticationForAuth(ctx, requestID, body, bootstrapHeaders, stage, refererPath, false)
}

func (c *PasswordLoginClient) postAuthenticationForAuth(ctx context.Context, requestID string, body []byte, bootstrapHeaders http.Header, stage, refererPath string, sso bool) (*PasswordLoginSession, error) {
	defer clear(body)
	headers := c.rscHeaders(bootstrapHeaders, refererPath, "d_flagship3_login")
	if headers == nil {
		return nil, &PasswordLoginError{Kind: PasswordLoginUnsupported, Stage: "bootstrap_headers"}
	}
	data, resp, err := c.request(ctx, stage, http.MethodPost, serverRequestPath(requestID), body, headers)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		if location, err := resp.Location(); err == nil && c.sameOrigin(location) && strings.HasPrefix(location.Path, "/checkpoint/") {
			return nil, c.checkpointError(ctx, location, stage, resp.StatusCode)
		}
		return nil, &PasswordLoginError{Kind: PasswordLoginChallenge, Stage: stage, Status: resp.StatusCode}
	}
	result, err := parseLoginResponse(data, sso)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to parse password login response")
		return nil, &PasswordLoginError{Kind: PasswordLoginBadResponse, Stage: stage, Status: resp.StatusCode}
	}
	if len(result.Response.Errors) > 0 || result.InlineCredentialError {
		return nil, &PasswordLoginError{Kind: PasswordLoginRejected, Stage: stage, Status: resp.StatusCode}
	}
	if result.AppChallengeCompletion != nil {
		c.appChallengeCompletion = result.AppChallengeCompletion
	}
	locations := make([]string, 0, len(result.Response.CompletionAction.Actions)+len(result.SSOScreenURLs))
	for _, action := range result.Response.CompletionAction.Actions {
		locations = append(locations, action.Value.Content.URL.URLValue.URL)
	}
	locations = append(locations, result.SSOScreenURLs...)
	for _, location := range locations {
		parsed, err := url.Parse(location)
		if err != nil || parsed.User != nil || (parsed.IsAbs() && !c.sameOrigin(parsed)) || parsed.Host != "" && !parsed.IsAbs() {
			continue
		}
		if strings.HasPrefix(parsed.Path, "/checkpoint/") || parsed.Path == "/authwall" {
			return nil, c.checkpointError(ctx, parsed, stage, resp.StatusCode)
		}
		if sso && (strings.HasPrefix(parsed.Path, "/signup") || strings.HasPrefix(parsed.Path, "/reg/") || strings.HasPrefix(parsed.Path, "/start/")) {
			return nil, &PasswordLoginError{Kind: PasswordLoginRejected, Stage: stage, Status: resp.StatusCode}
		}
		if (parsed.Path == "/feed/" || parsed.Path == "/feed") && c.jar.GetCookie("li_at") != "" && c.jar.GetCookie(LinkedInCookieJSESSIONID) != "" {
			if err = ctx.Err(); err != nil {
				return nil, err
			}
			return &PasswordLoginSession{Cookies: c.jar, BrowserHeaders: c.headers.Clone()}, nil
		}
	}
	if result.AppChallenge != nil && c.appChallengeCompletion != nil {
		if app := newAppChallenge(result.AppChallenge, c.appChallengeCompletion); app != nil {
			checkpoint := &PasswordCheckpoint{client: c, path: refererPath, headers: bootstrapHeaders, app: app}
			return nil, &PasswordLoginError{Kind: PasswordLoginChallenge, Stage: stage, Status: resp.StatusCode, checkpoint: checkpoint}
		}
	}
	if result.ChallengeRoute != nil && requestID != passwordChallengeRouteRequest {
		screenID := "com.linkedin.sdui.flagshipnav.login.Login"
		if screen := bootstrapHeaders.Get("X-Li-Leaf-Screen-Id"); strings.HasPrefix(screen, "com.linkedin.sdui.") {
			screenID = screen
		}
		body, err := marshalLoginAction(result.ChallengeRoute, []any{}, screenID)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to marshal challenge route action")
			return nil, &PasswordLoginError{Kind: PasswordLoginUnsupported, Stage: "challenge_route"}
		}
		return c.postAuthentication(ctx, passwordChallengeRouteRequest, body, bootstrapHeaders, "challenge_route", refererPath)
	}
	return nil, &PasswordLoginError{Kind: PasswordLoginBadResponse, Stage: "completion", Status: resp.StatusCode}
}

func IsPasswordLoginError(err error, kind PasswordLoginErrorKind) bool {
	var loginErr *PasswordLoginError
	return errors.As(err, &loginErr) && loginErr.Kind == kind
}
