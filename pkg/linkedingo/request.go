// mautrix-linkedin - A Matrix-LinkedIn puppeting bridge.
// Copyright (C) 2025 Sumner Evans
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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exerrors"
	"go.mau.fi/util/shape"
)

func (c *Client) getCSRFToken() string {
	return c.jar.GetCookie(LinkedInCookieJSESSIONID)
}

type authedRequest struct {
	parseErr error

	method      string
	url         *url.URL
	header      http.Header
	queryParams url.Values
	rawQuery    string
	body        io.Reader

	skipSessionCheck bool
	retryThrottled   bool

	client *Client
}

var (
	ErrTokenInvalidated = errors.New("access token is no longer valid")
)

// ResponseError is returned when LinkedIn answers with a non-2xx status. It is a typed
// error so callers can branch on the status code instead of parsing the message.
type ResponseError struct {
	StatusCode       int
	Code             string
	ServiceErrorCode int
	ExceptionClass   string
}

func (re *ResponseError) Error() string {
	var details []string
	if re.Code != "" {
		details = append(details, "code "+re.Code)
	}
	if re.ServiceErrorCode != 0 {
		details = append(details, fmt.Sprintf("service error code %d", re.ServiceErrorCode))
	}
	if re.ExceptionClass != "" {
		details = append(details, "exception "+re.ExceptionClass)
	}
	if len(details) > 0 {
		return fmt.Sprintf("unexpected status code %d (%s)", re.StatusCode, strings.Join(details, ", "))
	}
	return fmt.Sprintf("unexpected status code %d", re.StatusCode)
}

var errorTokenRegex = regexp.MustCompile(`^[A-Za-z0-9_.$-]{1,128}$`)

type errorResponseBody struct {
	Code             string             `json:"code"`
	ServiceErrorCode int                `json:"serviceErrorCode"`
	ExceptionClass   string             `json:"exceptionClass"`
	Data             *errorResponseBody `json:"data"`
}

func (re *ResponseError) readBody(body io.Reader) []byte {
	raw, err := io.ReadAll(io.LimitReader(body, 64*1024))
	if err != nil || len(raw) == 0 {
		return nil
	}
	var parsed errorResponseBody
	if json.NewDecoder(bytes.NewReader(raw)).Decode(&parsed) != nil {
		return raw
	}
	if parsed.Data != nil && parsed.Code == "" && parsed.ServiceErrorCode == 0 && parsed.ExceptionClass == "" {
		parsed = *parsed.Data
	}
	if errorTokenRegex.MatchString(parsed.Code) {
		re.Code = parsed.Code
	}
	re.ServiceErrorCode = parsed.ServiceErrorCode
	if errorTokenRegex.MatchString(parsed.ExceptionClass) {
		re.ExceptionClass = parsed.ExceptionClass
	}
	return raw
}

func (c *Client) checkHTTPRedirect(req *http.Request, via []*http.Request) error {
	if req.Response == nil {
		return nil
	}
	respCookies := req.Response.Cookies()
	for _, cookie := range respCookies {
		if cookie.Name == "li_at" && (cookie.Expires.Unix() == 0 || cookie.Value == "delete me") {
			return fmt.Errorf("%w: %s cookie was deleted", ErrTokenInvalidated, cookie.Name)
		}
	}
	// Don't allow redirects
	return http.ErrUseLastResponse
}

func (c *Client) newAuthedRequest(method, urlStr string) *authedRequest {
	if c == nil {
		return nil
	}
	ar := authedRequest{header: c.browserHeaders.Clone(), method: method, client: c}
	ar.url, ar.parseErr = url.Parse(urlStr)

	if ar.parseErr == nil {
		ar.queryParams = ar.url.Query()
	} else {
		ar.queryParams = url.Values{}
	}

	// Add default headers for every request
	ar.header.Add("Accept-Language", "en-US,en;q=0.9")

	return &ar
}

func (a *authedRequest) WithHeader(key, value string) *authedRequest {
	if a == nil {
		return nil
	}
	a.header.Set(key, value)
	return a
}

// WithQueryParam adds a query parameter to the request. If a raw query is set
// with [authedRequest.WithRawQuery], this will be ignored.
func (a *authedRequest) WithQueryParam(key, value string) *authedRequest {
	if a == nil {
		return nil
	}
	a.queryParams.Add(key, value)
	return a
}

func (a *authedRequest) WithRawQuery(raw string) *authedRequest {
	if a == nil {
		return nil
	}
	a.rawQuery = raw
	return a
}

func (a *authedRequest) WithGraphQLQuery(queryID string, variables map[string]string) *authedRequest {
	if a == nil {
		return nil
	}
	a.WithHeader("accept", contentTypeGraphQL)
	a.WithCSRF()
	a.WithXLIHeaders()

	var queryStr strings.Builder
	queryStr.WriteString("queryId=")
	queryStr.WriteString(queryID)
	queryStr.WriteString("&variables=")
	queryStr.WriteString(queriesToString(variables))
	a.rawQuery = queryStr.String()
	return a
}

func (a *authedRequest) WithCSRF() *authedRequest {
	if a == nil {
		return nil
	}
	return a.WithHeader("csrf-token", a.client.getCSRFToken())
}

// WithThrottleRetry retries 429 and 500 like the other transient 50x statuses.
// LinkedIn answers a burst of conversation deletes with 500 instead of 429.
func (a *authedRequest) WithThrottleRetry() *authedRequest {
	if a == nil {
		return nil
	}
	a.retryThrottled = true
	return a
}

func (a *authedRequest) WithoutSessionCheck() *authedRequest {
	if a == nil {
		return nil
	}
	a.skipSessionCheck = true
	return a
}

func (a *authedRequest) WithJSONPayload(payload any) *authedRequest {
	if a == nil {
		return nil
	}
	a.body = bytes.NewReader(exerrors.Must(json.Marshal(payload)))
	return a
}

func (a *authedRequest) WithBody(r io.Reader) *authedRequest {
	if a == nil {
		return nil
	}
	a.body = r
	return a
}

func (a *authedRequest) WithContentType(contentType string) *authedRequest {
	return a.WithHeader("content-type", contentType)
}

func (a *authedRequest) WithXLIHeaders() *authedRequest {
	if a == nil {
		return nil
	}
	return a.
		WithHeader("Referer", linkedInMessagingBaseURL+"/").
		WithHeader("X-LI-Page-Instance", a.client.pageInstance).
		WithHeader("X-LI-Track", a.client.xLITrack).
		WithHeader("X-RestLI-Protocol-Version", "2.0.0")
}

func (a *authedRequest) WithRealtimeConnectHeaders() *authedRequest {
	if a == nil {
		return nil
	}
	return a.
		WithHeader("Priority", "u=1, i").
		WithHeader("Sec-Fetch-Dest", "empty").
		WithHeader("Sec-Fetch-Mode", "cors").
		WithHeader("Sec-Fetch-Site", "same-origin").
		WithHeader("X-LI-Accept", contentTypeJSONLinkedInNormalized).
		WithHeader("X-LI-Query-Accept", contentTypeGraphQL).
		WithHeader("X-LI-Query-Map", realtimeQueryMap).
		WithHeader("X-LI-Recipe-Accept", contentTypeJSONLinkedInNormalized).
		WithHeader("X-LI-Recipe-Map", realtimeRecipeMap).
		WithHeader("X-LI-Realtime-Session", a.client.realtimeSessionID.String()).
		WithXLIHeaders()
}

func (a *authedRequest) WithWebpageHeaders() *authedRequest {
	if a == nil {
		return nil
	}
	return a.
		WithHeader("Priority", "u=0, i").
		WithHeader("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7").
		WithHeader("Cache-Control", "max-age=0").
		WithHeader("Sec-Fetch-Dest", "document").
		WithHeader("Sec-Fetch-Mode", "navigate").
		WithHeader("Sec-Fetch-Site", "none").
		WithHeader("Sec-Fetch-User", "?1").
		WithHeader("Upgrade-Insecure-Requests", "1")
}

var reqIDCounter atomic.Int64
var ErrClientIsNil = errors.New("client is nil")
var ErrMissingGraphQLData = errors.New("graphql response is missing data")

func (a *authedRequest) DoRaw(ctx context.Context) (*http.Response, error) {
	if a == nil {
		return nil, ErrClientIsNil
	}
	if a.parseErr != nil {
		return nil, withoutURL(a.parseErr)
	}
	if a.rawQuery != "" {
		a.url.RawQuery = a.rawQuery
	} else {
		_, ok := a.queryParams["v"]
		if ok {
			//avoid rearrange URL parameter to alphabetical order
		} else {
			a.url.RawQuery = a.queryParams.Encode()
		}
	}

	reqID := reqIDCounter.Add(1)
	log := zerolog.Ctx(ctx).With().
		Int64("req_id", reqID).
		Str("method", a.method).
		Str("url", redactURL(a.url.String())).
		Logger()
	ctx = log.WithContext(ctx)

	retryIn := 2 * time.Second
	for retryCount := 0; ; retryCount++ {
		start := time.Now()
		resp, err := a.doRawRetry(ctx)
		dur := time.Since(start)
		if errors.Is(err, context.Canceled) {
			return nil, err
		} else if errors.Is(err, ErrTokenInvalidated) {
			logEvt := log.Error()
			if resp != nil {
				_ = resp.Body.Close()
				logEvt.Int("status", resp.StatusCode)
			}
			logEvt.Err(err).
				Dur("duration", dur).
				Msg("Failed to send request")
			return nil, err
		} else if err != nil {
			if retryCount >= 5 {
				log.Err(err).
					Dur("duration", dur).
					Msg("Failed to send request, not retrying anymore")
				return nil, err
			}
			log.Warn().Err(err).
				Dur("duration", dur).
				Dur("retry_in", retryIn).
				Msg("Failed to send request, retrying")
		} else if resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout ||
			a.retryThrottled && (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusInternalServerError) {
			if retryCount >= 5 {
				log.Error().
					Dur("duration", dur).
					Int("status", resp.StatusCode).
					Msg("Retryable HTTP status while sending request, not retrying anymore")
				return resp, nil
			}
			log.Warn().
				Dur("duration", dur).
				Int("status", resp.StatusCode).
				Dur("retry_in", retryIn).
				Msg("Retryable HTTP status while sending request, retrying")
		} else {
			log.Debug().
				Int("status", resp.StatusCode).
				Dur("duration", dur).
				Msg("Request completed")
			return resp, nil
		}
		if resp != nil {
			_ = resp.Body.Close()
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(retryIn):
		}
		retryIn *= 2
	}
}

func (a *authedRequest) doRawRetry(ctx context.Context) (*http.Response, error) {
	if seeker, ok := a.body.(io.Seeker); ok {
		if _, err := seeker.Seek(0, io.SeekStart); err != nil {
			return nil, fmt.Errorf("failed to rewind request body: %w", err)
		}
	}
	body := a.body
	if _, ok := body.(io.Closer); ok {
		// The transport closes request bodies, which would break the rewind above on the next attempt.
		body = io.NopCloser(body)
	}
	req, err := http.NewRequestWithContext(ctx, a.method, a.url.String(), body)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare request: %w", err)
	}
	req.Header = a.header

	resp, err := a.client.http.Do(req)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			urlErr.URL = redactURL(urlErr.URL)
		}
		err = fmt.Errorf("failed to send request: %w", err)
		if errors.Is(err, ErrTokenInvalidated) {
			a.client.onAuthRejected(ctx, err)
		}
		return nil, err
	}
	// Signed media URLs answer 401 once they expire, so only requests authenticated by the session count.
	if resp.StatusCode == http.StatusUnauthorized && a.header.Get("csrf-token") != "" && !a.skipSessionCheck {
		a.client.onAuthRejected(ctx, fmt.Errorf("%s %s: %w", a.method, a.url.Path, &ResponseError{StatusCode: resp.StatusCode}))
	}
	return resp, nil
}

func redactURL(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	if query := parsed.Query(); query.Has("csrfToken") {
		query.Set("csrfToken", "REDACTED")
		parsed.RawQuery = query.Encode()
	}
	return parsed.String()
}

func (a *authedRequest) Do(ctx context.Context, out any) (*http.Response, error) {
	_, resp, err := a.doJSON(ctx, out)
	return resp, err
}

func (a *authedRequest) doJSON(ctx context.Context, out any) ([]byte, *http.Response, error) {
	resp, err := a.DoRaw(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		respErr := &ResponseError{StatusCode: resp.StatusCode}
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			raw := respErr.readBody(resp.Body)
			if len(bytes.TrimSpace(raw)) > 0 && respErr.Code == "" && respErr.ServiceErrorCode == 0 && respErr.ExceptionClass == "" {
				evt := zerolog.Ctx(ctx).Debug().
					Str("method", a.method).
					Str("url_shape", shape.URL(a.url.String())).
					Int("status", resp.StatusCode).
					Int("response_bytes", len(raw)).
					Strs("response_shape", shape.JSON(raw, 4))
				if queryID := a.url.Query().Get("queryId"); queryID != "" {
					evt.Str("query_id", queryID)
				}
				evt.Msg("Unmapped LinkedIn error response")
			}
		}
		return nil, resp, respErr
	}

	if out == nil {
		return nil, resp, nil
	}

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp, fmt.Errorf("failed to read response body: %w", err)
	}
	if err = json.Unmarshal(raw, out); err != nil {
		evt := zerolog.Ctx(ctx).Warn().Err(err).
			Str("method", a.method).
			Str("url_shape", shape.URL(a.url.String())).
			Int("status", resp.StatusCode).
			Int("response_bytes", len(raw)).
			Strs("response_shape", shape.JSON(raw, 8))
		if queryID := a.url.Query().Get("queryId"); queryID != "" {
			evt.Str("query_id", queryID)
		}
		evt.Msg("Failed to decode LinkedIn response body")
		return nil, resp, fmt.Errorf("failed to decode response body: %w", err)
	}
	return raw, resp, nil
}

func logMissingGraphQLData(ctx context.Context, queryID string, raw []byte) {
	zerolog.Ctx(ctx).Debug().
		Str("query_id", queryID).
		Strs("response_shape", shape.JSON(raw, 4)).
		Msg("GraphQL response is missing expected data")
}

func queriesToString(queries map[string]string) string {
	var queryStr strings.Builder
	queryStr.WriteString("(")
	first := true
	for k, v := range queries {
		if v == "" {
			continue
		}
		if !first {
			queryStr.WriteString(",")
		}
		first = false
		queryStr.WriteString(k)
		queryStr.WriteByte(':')
		queryStr.WriteString(v)
	}
	queryStr.WriteString(")")
	return queryStr.String()
}
