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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"slices"
	"sync"

	"go.mau.fi/util/exerrors"
	"golang.org/x/net/publicsuffix"
)

// StringCookieJar is an [http.CookieJar] implementation that is backed by a
// dictionary of name -> [http.Cookie] values. It also implements
// [json.Marshaler] and [json.Unmarshaler] which allow it to be saved as a
// string.
//
// The zero value is not a valid [StringCookieJar]. Use [NewEmptyStringCookieJar] to create
// a new [StringCookieJar].
type StringCookieJar struct {
	lock sync.RWMutex
	jar  *cookiejar.Jar
	// The cookies from before a response removed a session cookie. They're
	// marshaled instead of the live jar so that saving the login keeps them.
	lastSession []*http.Cookie
}

var sessionCookies = []string{"li_at", LinkedInCookieJSESSIONID}

var CookieBaseURL = exerrors.Must(url.Parse("https://www.linkedin.com"))

var ErrNoValidCookies = errors.New("no valid cookies in cookie header")

var (
	_ http.CookieJar   = (*StringCookieJar)(nil)
	_ json.Marshaler   = (*StringCookieJar)(nil)
	_ json.Unmarshaler = (*StringCookieJar)(nil)
)

// NewEmptyStringCookieJar creates an empty [StringCookieJar].
func NewEmptyStringCookieJar() *StringCookieJar {
	return &StringCookieJar{jar: newCookieJar()}
}

func newCookieJar() *cookiejar.Jar {
	return exerrors.Must(cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List}))
}

// NewJarFromCookieHeader creates a [StringCookieJar] from a cookie header string. It
// errors if parsing the cookie header fails.
func NewJarFromCookieHeader(cookieHeader string) (*StringCookieJar, error) {
	jar := NewEmptyStringCookieJar()
	return jar, jar.parseCookieHeaderString(cookieHeader)
}

func (s *StringCookieJar) Cookies(u *url.URL) []*http.Cookie {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.jar.Cookies(u)
}

func (s *StringCookieJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	s.updateCookies(u, cookies)
}

// updateCookies returns true if the marshaled cookies changed.
func (s *StringCookieJar) updateCookies(u *url.URL, cookies []*http.Cookie) bool {
	s.lock.Lock()
	defer s.lock.Unlock()
	before := s.jar.Cookies(CookieBaseURL)
	s.jar.SetCookies(u, cookies)
	after := s.jar.Cookies(CookieBaseURL)
	if s.lastSession != nil {
		if removedSessionCookie(s.lastSession, after) {
			return false
		}
		s.lastSession = nil
		return true
	} else if removedSessionCookie(before, after) {
		s.lastSession = before
		return false
	}
	return !slices.EqualFunc(before, after, func(a, b *http.Cookie) bool {
		return a.Name == b.Name && a.Value == b.Value
	})
}

func removedSessionCookie(before, after []*http.Cookie) bool {
	for _, name := range sessionCookies {
		hasName := func(c *http.Cookie) bool { return c.Name == name }
		if slices.ContainsFunc(before, hasName) && !slices.ContainsFunc(after, hasName) {
			return true
		}
	}
	return false
}

func (s *StringCookieJar) UnmarshalJSON(data []byte) (err error) {
	s.Clear()
	if data[0] == '"' {
		var cookieHeader string
		err = json.Unmarshal(data, &cookieHeader)
		if err != nil {
			return
		}
		return s.parseCookieHeaderString(cookieHeader)
	}
	var cookies []*http.Cookie
	err = json.Unmarshal(data, &cookies)
	if err != nil {
		return
	}
	s.SetCookies(CookieBaseURL, cookies)
	return
}

func (s *StringCookieJar) GetCookie(name string) string {
	for _, cookie := range s.Cookies(CookieBaseURL) {
		if cookie.Name == name {
			return cookie.Value
		}
	}
	return ""
}

func (s *StringCookieJar) MarshalJSON() ([]byte, error) {
	s.lock.RLock()
	defer s.lock.RUnlock()
	if s.lastSession != nil {
		return json.Marshal(s.lastSession)
	}
	return json.Marshal(s.jar.Cookies(CookieBaseURL))
}

func (s *StringCookieJar) Clear() {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.jar = newCookieJar()
	s.lastSession = nil
}

func (s *StringCookieJar) parseCookieHeaderString(cookieString string) error {
	cookies := (&http.Request{Header: http.Header{"Cookie": {cookieString}}}).Cookies()
	if len(cookies) == 0 {
		return ErrNoValidCookies
	}
	s.SetCookies(CookieBaseURL, cookies)
	return nil
}
