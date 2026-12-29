package singleserve

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// strictRejectingJar behaves like WebKit: it drops Secure cookies set over
// loopback HTTP, including on .localhost hosts.
type strictRejectingJar struct{ http.CookieJar }

func (j strictRejectingJar) SetCookies(target *url.URL, cookies []*http.Cookie) {
	var kept []*http.Cookie
	for _, cookie := range cookies {
		if !cookie.Secure {
			kept = append(kept, cookie)
		}
	}
	j.CookieJar.SetCookies(target, kept)
}

type cookieFallbackFixture struct {
	server *Server
	launch *Launch
	clock  *manualClock
	start  time.Time
	seen   chan string
}

func newCookieFallbackFixture(t *testing.T) cookieFallbackFixture {
	t.Helper()
	start := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	clock := newManualClock(start)
	seen := make(chan string, 8)
	server, err := newServer(Options{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Get("Cookie")
		w.WriteHeader(http.StatusNoContent)
	})}, clock, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	launch, err := server.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = launch.Shutdown(context.Background()) })
	return cookieFallbackFixture{server: server, launch: launch, clock: clock, start: start, seen: seen}
}

func (f cookieFallbackFixture) post(t *testing.T, client *http.Client, token string, check bool) *http.Response {
	t.Helper()
	headers := http.Header{
		bootstrapHeader: []string{token},
		"Origin":        []string{strings.TrimSuffix(f.launch.BaseURL(), "/")},
	}
	if check {
		headers.Set(cookieCheckHeader, "1")
	}
	return mustRequest(t, client, http.MethodPost, f.launch.BaseURL()+"_singleserve/bootstrap", headers)
}

func (f cookieFallbackFixture) requireStatus(t *testing.T, client *http.Client, token string, check bool, want int) *http.Response {
	t.Helper()
	response := f.post(t, client, token, check)
	closeBody(t, response)
	if response.StatusCode != want {
		t.Fatalf("bootstrap (check=%v) status = %d, want %d", check, response.StatusCode, want)
	}
	return response
}

func webkitLikeClient(t *testing.T) *http.Client {
	t.Helper()
	client := newDirectClient(t, true)
	client.Jar = strictRejectingJar{client.Jar}
	return client
}

func TestCookieFallbackServesBrowsersThatDropSecureLoopbackCookies(t *testing.T) {
	fixture := newCookieFallbackFixture(t)
	browser := webkitLikeClient(t)
	token := bootstrapTokenFromLaunchURL(t, fixture.launch.URL())

	fixture.requireStatus(t, browser, token, false, http.StatusOK)
	response := fixture.requireStatus(t, browser, token, true, http.StatusOK)
	cookies := response.Cookies()
	if len(cookies) != 1 || cookies[0].Name != fixture.server.fallbackCookie || strings.HasPrefix(cookies[0].Name, "__Host-") || cookies[0].Value == token ||
		!cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode || cookies[0].Path != "/" || cookies[0].Domain != "" || cookies[0].MaxAge != 0 || !cookies[0].Expires.IsZero() || cookies[0].Secure {
		t.Fatalf("unexpected fallback cookie: %#v", cookies)
	}

	request, err := http.NewRequest(http.MethodGet, fixture.launch.BaseURL(), nil)
	if err != nil {
		t.Fatal(err)
	}
	request.AddCookie(&http.Cookie{Name: "application", Value: "keep"})
	application, err := browser.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	closeBody(t, application)
	if application.StatusCode != http.StatusNoContent {
		t.Fatalf("fallback session status = %d", application.StatusCode)
	}
	if got := <-fixture.seen; got != "application=keep" {
		t.Fatalf("application cookies = %q", got)
	}

	unsafe := mustRequest(t, browser, http.MethodPost, fixture.launch.BaseURL(), nil)
	closeBody(t, unsafe)
	if unsafe.StatusCode != http.StatusForbidden {
		t.Fatalf("fallback request without Origin status = %d", unsafe.StatusCode)
	}

	// Another browser cannot reuse the finished link in either step.
	fixture.requireStatus(t, webkitLikeClient(t), token, true, http.StatusUnauthorized)
	fixture.requireStatus(t, webkitLikeClient(t), token, false, http.StatusUnauthorized)
}

func TestCookieFallbackIsNeverIssuedWhenStrictCookieWorks(t *testing.T) {
	fixture := newCookieFallbackFixture(t)
	browser := newDirectClient(t, true)
	token := bootstrapTokenFromLaunchURL(t, fixture.launch.URL())

	fixture.requireStatus(t, browser, token, false, http.StatusOK)
	if cookies := fixture.requireStatus(t, browser, token, true, http.StatusOK).Cookies(); len(cookies) != 0 {
		t.Fatalf("strict browser received fallback cookies: %#v", cookies)
	}
	fixture.requireStatus(t, webkitLikeClient(t), token, true, http.StatusUnauthorized)

	request, err := http.NewRequest(http.MethodGet, fixture.launch.BaseURL(), nil)
	if err != nil {
		t.Fatal(err)
	}
	request.AddCookie(&http.Cookie{Name: fixture.server.fallbackCookie, Value: fixture.server.sessionToken})
	response, err := newDirectClient(t, false).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	closeBody(t, response)
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unissued fallback cookie status = %d", response.StatusCode)
	}
}

func TestCookieFallbackRequiresAFreshExchange(t *testing.T) {
	fixture := newCookieFallbackFixture(t)
	token := bootstrapTokenFromLaunchURL(t, fixture.launch.URL())

	fixture.requireStatus(t, webkitLikeClient(t), token, true, http.StatusUnauthorized)
	fixture.requireStatus(t, webkitLikeClient(t), token, false, http.StatusOK)
	fixture.requireStatus(t, webkitLikeClient(t), "wrong-token", true, http.StatusUnauthorized)
	fixture.clock.advance(fixture.start.Add(cookieCheckTimeout))
	fixture.requireStatus(t, webkitLikeClient(t), token, true, http.StatusUnauthorized)

	renewedURL, err := fixture.launch.NewBootstrapURL()
	if err != nil {
		t.Fatal(err)
	}
	renewed := bootstrapTokenFromLaunchURL(t, renewedURL)
	browser := webkitLikeClient(t)
	fixture.requireStatus(t, browser, token, true, http.StatusUnauthorized)
	fixture.requireStatus(t, browser, renewed, false, http.StatusOK)
	fixture.requireStatus(t, browser, renewed, true, http.StatusOK)
	// Revisiting the consumed link in the same browser still recovers.
	fixture.requireStatus(t, browser, renewed, false, http.StatusOK)
}

func TestCookieFallbackRejectsAmbiguousCookies(t *testing.T) {
	fixture := newCookieFallbackFixture(t)
	browser := webkitLikeClient(t)
	token := bootstrapTokenFromLaunchURL(t, fixture.launch.URL())
	fixture.requireStatus(t, browser, token, false, http.StatusOK)
	fixture.requireStatus(t, browser, token, true, http.StatusOK)

	valid := &http.Cookie{Name: fixture.server.fallbackCookie, Value: fixture.server.sessionToken}
	for name, extra := range map[string]*http.Cookie{
		"duplicate fallback": {Name: fixture.server.fallbackCookie, Value: "hostile"},
		"invalid strict":     {Name: fixture.server.cookie, Value: "hostile"},
	} {
		request, err := http.NewRequest(http.MethodGet, fixture.launch.BaseURL(), nil)
		if err != nil {
			t.Fatal(err)
		}
		request.AddCookie(valid)
		request.AddCookie(extra)
		response, err := newDirectClient(t, false).Do(request)
		if err != nil {
			t.Fatal(err)
		}
		closeBody(t, response)
		if response.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s status = %d", name, response.StatusCode)
		}
	}
}
