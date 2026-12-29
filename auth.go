package singleserve

import (
	"crypto/subtle"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const strictCookiePrefix = "__Host-"

type authenticationMode uint8

const (
	authenticationNone authenticationMode = iota
	authenticationProgrammatic
	authenticationBrowserSession
)

func (s *Server) authenticatedHandler(baseURL string) http.Handler {
	expectedHost := strings.TrimSuffix(strings.TrimPrefix(baseURL, "http://"), "/")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !sameLaunchHost(r, expectedHost) {
			writeControlError(w, http.StatusMisdirectedRequest, "host_forbidden", "Request host is not allowed")
			return
		}
		if s.handleBootstrap(w, r, baseURL) {
			return
		}

		mode := s.authenticationMode(r)
		if mode == authenticationNone {
			writeControlError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
			return
		}
		if !originAllowed(r, baseURL, mode) {
			writeControlError(w, http.StatusForbidden, "origin_forbidden", "Request origin is not allowed")
			return
		}
		if r.URL.Path == strings.TrimSuffix(ControlPath, "/") || strings.HasPrefix(r.URL.Path, ControlPath) {
			s.handleControl(w, r)
			return
		}
		s.handler.ServeHTTP(w, s.stripAuthentication(r))
	})
}

func (s *Server) authenticationMode(r *http.Request) authenticationMode {
	if s == nil || r == nil {
		return authenticationNone
	}
	programCredentials := r.Header.Values(TokenHeader)
	if len(programCredentials) > 0 {
		if len(programCredentials) == 1 && tokenMatches(programCredentials[0], s.programToken) {
			return authenticationProgrammatic
		}
		return authenticationNone
	}
	if s.hasBrowserSession(r) {
		return authenticationBrowserSession
	}
	return authenticationNone
}

func (s *Server) hasBrowserSession(r *http.Request) bool {
	if s == nil || r == nil {
		return false
	}
	cookies := r.CookiesNamed(s.cookie)
	if len(cookies) == 0 {
		s.authMu.Lock()
		issued := s.fallbackIssued
		s.authMu.Unlock()
		if !issued {
			return false
		}
		cookies = r.CookiesNamed(s.fallbackCookie)
	}
	return len(cookies) == 1 && tokenMatches(cookies[0].Value, s.sessionToken)
}

func (s *Server) consumeBootstrap(candidate string) bool {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	now := s.clock.Now()
	if s.bootstrapConsumed || s.bootstrapExpiresAt.IsZero() || !now.Before(s.bootstrapExpiresAt) {
		return false
	}
	if !tokenMatches(candidate, s.bootstrapToken) {
		return false
	}
	s.bootstrapConsumed = true
	s.cookieCheckUntil = now.Add(cookieCheckTimeout)
	return true
}

// finishCookieCheck closes the single check that follows a bootstrap exchange.
// strictAccepted reports that the browser returned the session cookie. If it did
// not, a successful check permits the fallback cookie. The browser proves which
// cookie it accepts, so no engine is identified and none is downgraded by name.
func (s *Server) finishCookieCheck(candidate string, strictAccepted bool) bool {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if !s.bootstrapConsumed || !s.clock.Now().Before(s.cookieCheckUntil) || !tokenMatches(candidate, s.bootstrapToken) {
		return false
	}
	s.cookieCheckUntil = time.Time{}
	if !strictAccepted {
		s.fallbackIssued = true
	}
	return true
}

func tokenMatches(candidate, token string) bool {
	if candidate == "" || token == "" || len(candidate) != len(token) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(token)) == 1
}

func (s *Server) setLaunchCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     s.cookie,
		Value:    s.sessionToken,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   true,
	})
}

// setFallbackCookie serves engines, such as WebKit, that drop Secure cookies
// over loopback HTTP. It cannot use the __Host- prefix, which requires Secure,
// so those engines let a sibling .localhost service add a cookie with the same
// name. The name is secret, and a duplicate fails authentication.
func (s *Server) setFallbackCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     s.fallbackCookie,
		Value:    s.sessionToken,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) stripAuthentication(r *http.Request) *http.Request {
	if r == nil {
		return r
	}
	clone := r.Clone(r.Context())
	clone.Header = r.Header.Clone()
	clone.Header.Del(TokenHeader)
	clone.Header.Del(bootstrapHeader)
	clone.Header.Del(cookieCheckHeader)
	clone.Header.Del(TabHeader)
	clone.Header.Del("Cookie")
	for _, cookie := range r.Cookies() {
		if cookie.Name != s.cookie && cookie.Name != s.fallbackCookie {
			clone.AddCookie(cookie)
		}
	}
	if r.URL != nil {
		clone.URL = cloneURL(r.URL)
		query := clone.URL.Query()
		query.Del("singleserve_token")
		query.Del("singleserve_bootstrap")
		clone.URL.RawQuery = query.Encode()
		if clone.RequestURI != "" {
			clone.RequestURI = clone.URL.RequestURI()
		}
	}
	return clone
}

func cloneURL(source *url.URL) *url.URL {
	clone := *source
	return &clone
}

func sameLaunchHost(r *http.Request, expectedHost string) bool {
	return r != nil && r.Host != "" && strings.EqualFold(r.Host, expectedHost)
}

func originAllowed(r *http.Request, baseURL string, mode authenticationMode) bool {
	if r == nil {
		return false
	}
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return mode == authenticationProgrammatic || r.Method == http.MethodGet || r.Method == http.MethodHead
	}
	if len(origins) != 1 || origins[0] == "" {
		return false
	}
	return origins[0] == strings.TrimSuffix(baseURL, "/")
}
