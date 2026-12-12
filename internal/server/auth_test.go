package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"tagarr/internal/auth"
	"tagarr/internal/store"
)

type uiClient struct {
	t    *testing.T
	base string
	c    *http.Client
	csrf string
}

func newUIClient(t *testing.T, s *stack) *uiClient {
	jar, _ := cookiejar.New(nil)
	return &uiClient{t: t, base: s.srv.URL, c: &http.Client{Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

var csrfMeta = regexp.MustCompile(`<meta name="csrf-token" content="([0-9a-f]+)">`)

func (u *uiClient) do(method, path string, form url.Values, hdr map[string]string) (*http.Response, string) {
	u.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(method, u.base+path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := u.c.Do(req)
	if err != nil {
		u.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if m := csrfMeta.FindSubmatch(b); m != nil {
		u.csrf = string(m[1])
	}
	return resp, string(b)
}

func (u *uiClient) get(path string) (*http.Response, string) { return u.do("GET", path, nil, nil) }

// post sends a form with the current CSRF token.
func (u *uiClient) post(path string, form url.Values) (*http.Response, string) {
	if form == nil {
		form = url.Values{}
	}
	form.Set("_csrf", u.csrf)
	return u.do("POST", path, form, nil)
}

func expect(t *testing.T, resp *http.Response, status int, location string) {
	t.Helper()
	if resp.StatusCode != status {
		t.Fatalf("%s %s: status %d, want %d", resp.Request.Method, resp.Request.URL.Path, resp.StatusCode, status)
	}
	if location != "" && resp.Header.Get("Location") != location {
		t.Fatalf("%s %s: location %q, want %q", resp.Request.Method, resp.Request.URL.Path, resp.Header.Get("Location"), location)
	}
}

// setupAdmin runs first-run setup and returns a logged-in client.
func setupAdmin(t *testing.T, s *stack) *uiClient {
	u := newUIClient(t, s)
	resp, _ := u.get("/")
	expect(t, resp, http.StatusSeeOther, "/setup")
	resp, _ = u.get("/setup")
	expect(t, resp, http.StatusOK, "")
	resp, _ = u.post("/setup", url.Values{"username": {"admin"}, "password": {"s3cret-pass"}, "confirm": {"s3cret-pass"}})
	expect(t, resp, http.StatusSeeOther, "/")
	return u
}

func TestFirstRunSetupOnlyOnce(t *testing.T) {
	s := newStack(t)
	u := newUIClient(t, s)
	u.get("/setup")

	// Validation.
	resp, body := u.post("/setup", url.Values{"username": {"admin"}, "password": {"short"}, "confirm": {"short"}})
	expect(t, resp, http.StatusUnprocessableEntity, "")
	if !strings.Contains(body, "at least 8") {
		t.Fatal("missing password length error")
	}
	resp, _ = u.post("/setup", url.Values{"username": {"admin"}, "password": {"s3cret-pass"}, "confirm": {"different1"}})
	expect(t, resp, http.StatusUnprocessableEntity, "")

	resp, _ = u.post("/setup", url.Values{"username": {"admin"}, "password": {"s3cret-pass"}, "confirm": {"s3cret-pass"}})
	expect(t, resp, http.StatusSeeOther, "/")
	var sess *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookie {
			sess = c
		}
	}
	if sess == nil || !sess.HttpOnly || sess.SameSite != http.SameSiteLaxMode || sess.Secure {
		t.Fatalf("session cookie attributes: %+v (plain http must not set Secure)", sess)
	}
	resp, body = u.get("/")
	expect(t, resp, http.StatusOK, "")
	if !strings.Contains(body, "Dashboard") {
		t.Fatal("dashboard not shown after setup")
	}

	// A second visitor can't run setup again.
	other := newUIClient(t, s)
	resp, _ = other.get("/setup")
	expect(t, resp, http.StatusSeeOther, "/login")
	other.get("/login")
	resp, _ = other.post("/setup", url.Values{"username": {"evil"}, "password": {"s3cret-pass"}, "confirm": {"s3cret-pass"}})
	expect(t, resp, http.StatusSeeOther, "/login")
	if _, err := s.store.CreateFirstUser(context.Background(), "evil", "x"); !errors.Is(err, store.ErrExists) {
		t.Fatalf("CreateFirstUser with existing user: %v", err)
	}
	if n, _ := s.store.UserCount(context.Background()); n != 1 {
		t.Fatalf("%d users", n)
	}
}

func TestLoginLogoutAndRateLimit(t *testing.T) {
	s := newStack(t)
	setupAdmin(t, s)

	u := newUIClient(t, s)
	resp, _ := u.get("/sources")
	expect(t, resp, http.StatusSeeOther, "/login?next=%2Fsources")
	u.get("/login")

	resp, body := u.post("/login", url.Values{"username": {"admin"}, "password": {"wrong-password"}})
	expect(t, resp, http.StatusUnauthorized, "")
	if !strings.Contains(body, "Wrong username or password") {
		t.Fatal("no error shown")
	}
	// Unknown users get the same answer.
	resp, _ = u.post("/login", url.Values{"username": {"nobody"}, "password": {"wrong-password"}})
	expect(t, resp, http.StatusUnauthorized, "")

	resp, _ = u.post("/login", url.Values{"username": {"ADMIN"}, "password": {"s3cret-pass"}, "next": {"/sources"}})
	expect(t, resp, http.StatusSeeOther, "/sources")
	resp, _ = u.get("/sources")
	expect(t, resp, http.StatusOK, "")

	// Open redirects are refused.
	v := newUIClient(t, s)
	v.get("/login")
	resp, _ = v.post("/login", url.Values{"username": {"admin"}, "password": {"s3cret-pass"}, "next": {"//evil.example"}})
	expect(t, resp, http.StatusSeeOther, "/")

	// Logout invalidates the session server-side, even if the cookie is replayed.
	var token string
	su, _ := url.Parse(s.srv.URL)
	for _, c := range u.c.Jar.Cookies(su) {
		if c.Name == sessionCookie {
			token = c.Value
		}
	}
	resp, _ = u.post("/logout", nil)
	expect(t, resp, http.StatusSeeOther, "/login")
	replay := newUIClient(t, s)
	replay.c.Jar.SetCookies(su, []*http.Cookie{{Name: sessionCookie, Value: token}})
	resp, _ = replay.get("/settings")
	expect(t, resp, http.StatusSeeOther, "/login?next=%2Fsettings")

	// Rate limit: 5 failures per user, then 429 even with the right password.
	w := newUIClient(t, s)
	w.get("/login")
	for i := 0; i < 5; i++ { // the successful login above reset the earlier failure
		resp, _ = w.post("/login", url.Values{"username": {"admin"}, "password": {"nope-nope"}})
		expect(t, resp, http.StatusUnauthorized, "")
	}
	resp, _ = w.post("/login", url.Values{"username": {"admin"}, "password": {"s3cret-pass"}})
	expect(t, resp, http.StatusTooManyRequests, "")
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("no Retry-After")
	}

	// A forged trusted-browser cookie doesn't help ...
	forged := newUIClient(t, s)
	forged.c.Jar.SetCookies(su, []*http.Cookie{{Name: deviceCookie, Value: strings.Repeat("0", 64)}})
	forged.get("/login")
	resp, _ = forged.post("/login", url.Values{"username": {"admin"}, "password": {"s3cret-pass"}})
	expect(t, resp, http.StatusTooManyRequests, "")
	// ... but a browser that logged in before isn't locked out by those failures ...
	u.get("/login")
	resp, _ = u.post("/login", url.Values{"username": {"admin"}, "password": {"s3cret-pass"}})
	expect(t, resp, http.StatusSeeOther, "/")
	var device *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == deviceCookie {
			device = c
		}
	}
	if device == nil || !device.HttpOnly || device.SameSite != http.SameSiteStrictMode {
		t.Fatalf("trusted-browser cookie: %+v", device)
	}
	// ... and a trusted browser's own failures still count against it.
	u.get("/")
	resp, _ = u.post("/logout", nil)
	expect(t, resp, http.StatusSeeOther, "/login")
	u.get("/login")
	for i := 0; i < 10; i++ {
		resp, _ = u.post("/login", url.Values{"username": {"admin"}, "password": {"nope-nope"}})
		expect(t, resp, http.StatusUnauthorized, "")
	}
	resp, _ = u.post("/login", url.Values{"username": {"admin"}, "password": {"s3cret-pass"}})
	expect(t, resp, http.StatusTooManyRequests, "")
}

func TestPasswordChangeRevokesTrustedBrowsers(t *testing.T) {
	s := newStack(t)
	u := setupAdmin(t, s)
	other := newUIClient(t, s)
	other.get("/login")
	resp, _ := other.post("/login", url.Values{"username": {"admin"}, "password": {"s3cret-pass"}})
	expect(t, resp, http.StatusSeeOther, "/")
	usr, _ := s.store.UserByName(context.Background(), "admin")
	req := httptest.NewRequest("GET", "/", nil)
	for _, c := range other.c.Jar.Cookies(mustURL(s.srv.URL)) {
		req.AddCookie(c)
	}
	if !s.server.trustedDevice(req, usr) {
		t.Fatal("browser not trusted after login")
	}
	u.get("/settings")
	resp, _ = u.post("/settings/account", url.Values{"username": {"admin"}, "current_password": {"s3cret-pass"},
		"new_password": {"n3w-password"}, "confirm": {"n3w-password"}})
	expect(t, resp, http.StatusSeeOther, "/settings?ok=account")
	usr, _ = s.store.UserByName(context.Background(), "admin")
	if s.server.trustedDevice(req, usr) {
		t.Fatal("old trusted-browser cookie still valid after a password change")
	}
	req = httptest.NewRequest("GET", "/", nil)
	for _, c := range u.c.Jar.Cookies(mustURL(s.srv.URL)) {
		req.AddCookie(c)
	}
	if !s.server.trustedDevice(req, usr) {
		t.Fatal("the browser that changed the password lost its trust")
	}
}

func TestNewInstallRequiresKey(t *testing.T) {
	ctx := context.Background()
	s := newStack(t)
	if _, err := s.store.DB.ExecContext(ctx, `DELETE FROM settings WHERE key = 'metadata_auth'`); err != nil {
		t.Fatal(err)
	}
	if err := s.server.loadSettings(ctx); err != nil {
		t.Fatal(err)
	}
	if mode, _ := s.server.rt.metadataAuth(); mode != AuthKey {
		t.Fatalf("new install mode %q, want key", mode)
	}
}

func TestSecurityHeadersAndErrors(t *testing.T) {
	s := newStackWith(t, func(o *Options) { o.Proxies, _ = auth.ParseProxies([]string{"127.0.0.1"}) })
	u := setupAdmin(t, s)
	resp, _ := u.get("/")
	for _, h := range []string{"Content-Security-Policy", "Cross-Origin-Opener-Policy", "Permissions-Policy", "X-Frame-Options"} {
		if resp.Header.Get(h) == "" {
			t.Errorf("missing %s", h)
		}
	}
	if resp.Header.Get("Strict-Transport-Security") != "" {
		t.Error("HSTS over plain http")
	}
	resp, _ = u.do("GET", "/", nil, map[string]string{"X-Forwarded-Proto": "https"})
	if resp.Header.Get("Strict-Transport-Security") == "" {
		t.Error("no HSTS over https")
	}
	// The flash text is fixed: a link can't make the page say something else.
	_, body := u.get("/settings?ok=lidarr&v=Visit+evil.example")
	if strings.Contains(body, "evil.example") {
		t.Error("query text shown in the flash")
	}
}

func TestCSRF(t *testing.T) {
	s := newStack(t)
	u := setupAdmin(t, s)
	u.get("/settings")

	// Missing token.
	resp, _ := u.do("POST", "/settings/cache", url.Values{}, nil)
	expect(t, resp, http.StatusForbidden, "")
	// Wrong token.
	resp, _ = u.do("POST", "/settings/cache", url.Values{"_csrf": {strings.Repeat("0", 64)}}, nil)
	expect(t, resp, http.StatusForbidden, "")
	// Header (HTMX) works.
	resp, _ = u.do("POST", "/settings/cache", url.Values{}, map[string]string{csrfHeader: u.csrf})
	expect(t, resp, http.StatusSeeOther, "/settings?ok=cache")
	// Cross-origin requests are refused even with a token.
	resp, _ = u.do("POST", "/settings/cache", url.Values{"_csrf": {u.csrf}}, map[string]string{"Origin": "http://evil.example"})
	expect(t, resp, http.StatusForbidden, "")
	resp, _ = u.post("/settings/cache", nil)
	expect(t, resp, http.StatusSeeOther, "/settings?ok=cache")

	// Login form: double-submit token required.
	v := newUIClient(t, s)
	resp, _ = v.do("POST", "/login", url.Values{"username": {"admin"}, "password": {"s3cret-pass"}}, nil)
	expect(t, resp, http.StatusForbidden, "")
}

func TestAccountChangeLogsOutOtherSessions(t *testing.T) {
	s := newStack(t)
	a := setupAdmin(t, s)
	b := newUIClient(t, s)
	b.get("/login")
	resp, _ := b.post("/login", url.Values{"username": {"admin"}, "password": {"s3cret-pass"}})
	expect(t, resp, http.StatusSeeOther, "/")

	a.get("/settings")
	resp, _ = a.post("/settings/account", url.Values{"username": {"admin"}, "current_password": {"bad"}, "new_password": {"another-pass"}, "confirm": {"another-pass"}})
	expect(t, resp, http.StatusUnprocessableEntity, "")
	resp, _ = a.post("/settings/account", url.Values{"username": {"root"}, "current_password": {"s3cret-pass"}, "new_password": {"another-pass"}, "confirm": {"another-pass"}})
	expect(t, resp, http.StatusSeeOther, "/settings?ok=account")
	resp, _ = a.get("/settings")
	expect(t, resp, http.StatusOK, "")
	resp, _ = b.get("/settings")
	expect(t, resp, http.StatusSeeOther, "/login?next=%2Fsettings")

	u, _ := s.store.UserByName(context.Background(), "root")
	if ok, _ := auth.VerifyPassword(u.PasswordHash, "another-pass"); !ok {
		t.Fatal("password not changed")
	}
}

// metadataReq sends a request straight to the handler with a chosen peer address.
func metadataReq(s *stack, remote, path string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", path, nil)
	r.RemoteAddr = remote
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	s.server.Handler().ServeHTTP(w, r)
	return w
}

func TestMetadataAPIAccessModes(t *testing.T) {
	ctx := context.Background()
	s := newStackWith(t, func(o *Options) {
		o.Proxies, _ = auth.ParseProxies([]string{"172.16.0.0/12"})
	})
	_, key := s.server.rt.metadataAuth()
	if len(key) != 32 {
		t.Fatalf("no API key generated: %q", key)
	}
	ok := func(w *httptest.ResponseRecorder) bool { return w.Code == http.StatusOK }
	unauthorized := func(t *testing.T, w *httptest.ResponseRecorder) {
		t.Helper()
		// Never 404: Lidarr deletes entities on 404.
		if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), `"Unauthorized"`) {
			t.Fatalf("want 401 JSON, got %d %s", w.Code, w.Body.String())
		}
	}
	path := "/api/v0.4/artist/" + portisheadID

	// Default mode: lan.
	if !ok(metadataReq(s, "192.168.1.20:5000", path, nil)) || !ok(metadataReq(s, "172.18.0.3:5000", path, nil)) {
		t.Fatal("LAN client rejected in lan mode")
	}
	unauthorized(t, metadataReq(s, "203.0.113.7:5000", path, nil))
	unauthorized(t, metadataReq(s, "203.0.113.7:5000", "/api/v0.4/search?type=all&query=x", nil))
	if !ok(metadataReq(s, "203.0.113.7:5000", "/k/"+key+path, nil)) {
		t.Fatal("path key rejected")
	}
	if !ok(metadataReq(s, "203.0.113.7:5000", path, map[string]string{"X-Api-Key": key})) {
		t.Fatal("header key rejected")
	}
	// Spoofed X-Forwarded-For from an untrusted peer is ignored ...
	unauthorized(t, metadataReq(s, "203.0.113.7:5000", path, map[string]string{"X-Forwarded-For": "10.0.0.1"}))
	// ... and through a trusted proxy the real client counts (rightmost untrusted hop).
	unauthorized(t, metadataReq(s, "172.18.0.2:5000", path, map[string]string{"X-Forwarded-For": "10.0.0.1, 203.0.113.7"}))
	if !ok(metadataReq(s, "172.18.0.2:5000", path, map[string]string{"X-Forwarded-For": "192.168.1.9"})) {
		t.Fatal("LAN client behind trusted proxy rejected")
	}

	// key mode: even LAN clients need the key; a wrong key is always rejected.
	if err := s.server.setAuthMode(ctx, AuthKey); err != nil {
		t.Fatal(err)
	}
	unauthorized(t, metadataReq(s, "127.0.0.1:5000", path, nil))
	unauthorized(t, metadataReq(s, "127.0.0.1:5000", "/k/wrongkey"+path, nil))
	unauthorized(t, metadataReq(s, "127.0.0.1:5000", "/api/v0.4/recent/artist?since=0", nil))
	if !ok(metadataReq(s, "127.0.0.1:5000", "/k/"+key+path, nil)) {
		t.Fatal("key mode: path key rejected")
	}

	// open mode.
	if err := s.server.setAuthMode(ctx, AuthOpen); err != nil {
		t.Fatal(err)
	}
	if !ok(metadataReq(s, "203.0.113.7:5000", path, nil)) {
		t.Fatal("open mode rejected a client")
	}
	unauthorized(t, metadataReq(s, "203.0.113.7:5000", "/k/wrongkey"+path, nil))

	// The UI can switch modes and regenerate the key.
	u := setupAdmin(t, s)
	u.get("/settings")
	resp, _ := u.post("/settings/metadata", url.Values{"mode": {"key"}})
	expect(t, resp, http.StatusSeeOther, "/settings?ok=metadata")
	resp, _ = u.post("/settings/apikey", nil)
	expect(t, resp, http.StatusSeeOther, "/settings?ok=apikey")
	mode, newKey := s.server.rt.metadataAuth()
	if mode != AuthKey || newKey == key {
		t.Fatalf("mode %s, key changed %v", mode, newKey != key)
	}
	unauthorized(t, metadataReq(s, "127.0.0.1:5000", "/k/"+key+path, nil))
	if stored := s.store.SettingOr(ctx, keyMetadataAPIKey, ""); stored != newKey {
		t.Fatal("new key not persisted")
	}
}

func TestEnvLocksMetadataSettings(t *testing.T) {
	s := newStackWith(t, func(o *Options) { o.EnvAuthMode, o.EnvAPIKey = AuthKey, "envkey123" })
	mode, key := s.server.rt.metadataAuth()
	if mode != AuthKey || key != "envkey123" {
		t.Fatalf("env not applied: %s %s", mode, key)
	}
	u := setupAdmin(t, s)
	u.get("/settings")
	resp, body := u.post("/settings/apikey", nil)
	expect(t, resp, http.StatusUnprocessableEntity, "")
	if !strings.Contains(body, "TAGARR_METADATA_API_KEY") {
		t.Fatal("no explanation")
	}
	resp, _ = u.post("/settings/metadata", url.Values{"mode": {"open"}})
	expect(t, resp, http.StatusUnprocessableEntity, "")
	if m, _ := s.server.rt.metadataAuth(); m != AuthKey {
		t.Fatal("env-locked mode changed")
	}
}

func TestSourcesUI(t *testing.T) {
	ctx := context.Background()
	s := newStack(t)
	u := setupAdmin(t, s)
	resp, body := u.get("/sources")
	expect(t, resp, http.StatusOK, "")
	for _, label := range []string{"MusicBrainz", "Discogs", "Deezer", "Spotify", "Last.fm"} {
		if !strings.Contains(body, label) {
			t.Errorf("sources page lacks %s", label)
		}
	}
	htmx := map[string]string{"HX-Request": "true", csrfHeader: u.csrf}
	mbCfg, _ := s.sources.Config("musicbrainz")
	mbBase := mbCfg.Settings["base_url"]

	// Secrets are stored but never sent back.
	form := url.Values{"rate_limit_ms": {"1100"}, "cache_ttl_hours": {"168"}, "token": {"discogs-secret-token"}}
	resp, body = u.do("POST", "/sources/discogs", form, htmx)
	expect(t, resp, http.StatusOK, "")
	if !strings.Contains(body, "Saved.") || strings.Contains(body, "discogs-secret-token") {
		t.Fatalf("save: %s", body)
	}
	c, _ := s.sources.Config("discogs")
	if c.Settings["token"] != "discogs-secret-token" || c.CacheTTLSec != 168*3600 {
		t.Fatalf("stored: %+v", c)
	}
	// Empty secret keeps the stored value; clear_ removes it.
	form.Del("token")
	u.do("POST", "/sources/discogs", form, htmx)
	if c, _ := s.sources.Config("discogs"); c.Settings["token"] != "discogs-secret-token" {
		t.Fatal("empty field erased the secret")
	}
	_, page := u.get("/sources")
	if strings.Contains(page, "discogs-secret-token") {
		t.Fatal("secret leaked into the page")
	}
	form.Set("clear_token", "on")
	u.do("POST", "/sources/discogs", form, htmx)
	if c, _ := s.sources.Config("discogs"); c.Settings["token"] != "" {
		t.Fatal("secret not cleared")
	}

	// Providers that need credentials can't be enabled without them; invalid values are reported.
	resp, body = u.do("POST", "/sources/discogs", url.Values{"enabled": {"on"}, "rate_limit_ms": {"1100"}, "cache_ttl_hours": {"24"}}, htmx)
	if !strings.Contains(body, "needs a personal access token") {
		t.Fatalf("enabling discogs: %s", body)
	}
	_, body = u.do("POST", "/sources/musicbrainz", url.Values{"enabled": {"on"}, "rate_limit_ms": {"-5"}, "cache_ttl_hours": {"24"}}, htmx)
	if !strings.Contains(body, "rate limit must be") {
		t.Fatalf("negative rate: %s", body)
	}
	_, body = u.do("POST", "/sources/musicbrainz", url.Values{"enabled": {"on"}, "rate_limit_ms": {"0"}, "cache_ttl_hours": {"24"}, "base_url": {"ftp://x"}}, htmx)
	if !strings.Contains(body, "http(s) URL") {
		t.Fatalf("bad URL: %s", body)
	}

	// Test connection against the fake MusicBrainz.
	_, body = u.do("POST", "/sources/musicbrainz/test", url.Values{"enabled": {"on"}, "rate_limit_ms": {"0"}, "cache_ttl_hours": {"24"},
		"base_url": {mbBase}}, htmx)
	if !strings.Contains(body, "Connection works") {
		t.Fatalf("test connection: %s", body)
	}
	_, body = u.do("POST", "/sources/spotify/test", url.Values{"rate_limit_ms": {"250"}, "cache_ttl_hours": {"24"}}, htmx)
	if !strings.Contains(body, "client ID and client secret are required") {
		t.Fatalf("test spotify without credentials: %s", body)
	}

	// Reordering (drag and drop posts the full order; arrows move one step).
	resp, _ = u.do("POST", "/sources/order", url.Values{"names": {"deezer", "musicbrainz", "spotify"}}, htmx)
	expect(t, resp, http.StatusOK, "")
	var order []string
	for _, c := range s.sources.Configs() {
		order = append(order, c.Name)
	}
	if strings.Join(order, ",") != "deezer,musicbrainz,spotify,discogs,lastfm" {
		t.Fatalf("order after drag: %v", order)
	}
	resp, _ = u.do("POST", "/sources/musicbrainz/move?dir=up", url.Values{}, htmx)
	expect(t, resp, http.StatusOK, "")
	if s.sources.Configs()[0].Name != "musicbrainz" {
		t.Fatal("move up failed")
	}
	resp, _ = u.do("POST", "/sources/order", url.Values{"names": {"bogus"}}, htmx)
	expect(t, resp, http.StatusUnprocessableEntity, "")

	// Disabling MusicBrainz: an unknown artist is 503 (never 404, Lidarr would delete it); known ones are served.
	code, _, _ := s.get(t, "/api/v0.4/artist/"+portisheadID)
	if code != http.StatusOK {
		t.Fatalf("prefetch: %d", code)
	}
	_, body = u.do("POST", "/sources/musicbrainz", url.Values{"rate_limit_ms": {"0"}, "cache_ttl_hours": {"24"}, "base_url": {mbBase}}, htmx)
	if !strings.Contains(body, "Saved.") {
		t.Fatalf("disable: %s", body)
	}
	if s.svc.Registry.IsEnabled("musicbrainz") {
		t.Fatal("registry not updated")
	}
	if code, _, _ := s.get(t, "/api/v0.4/artist/0383dadf-2a4e-4d10-a46a-e9e041da8eb3"); code != http.StatusServiceUnavailable {
		t.Fatalf("unknown artist with MusicBrainz disabled: %d", code)
	}
	if code, _, _ := s.get(t, "/api/v0.4/artist/"+portisheadID); code != http.StatusOK {
		t.Fatalf("stored artist with MusicBrainz disabled: %d", code)
	}
	_ = ctx
}

// Behind a proxy that rewrites Host (nginx's default), the browser's Origin matches X-Forwarded-Host.
func TestCSRFBehindHostRewritingProxy(t *testing.T) {
	s := newStackWith(t, func(o *Options) { o.Proxies, _ = auth.ParseProxies([]string{"127.0.0.1"}) })
	u := newUIClient(t, s)
	hdr := map[string]string{"X-Forwarded-Host": "music.example.org", "X-Forwarded-Proto": "https"}
	u.do("GET", "/setup", nil, hdr)
	form := url.Values{"username": {"admin"}, "password": {"s3cret-pass"}, "confirm": {"s3cret-pass"}, "_csrf": {u.csrf}}
	hdr["Origin"] = "https://music.example.org"
	resp, _ := u.do("POST", "/setup", form, hdr)
	expect(t, resp, http.StatusSeeOther, "/")
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookie && !c.Secure {
			t.Fatal("HTTPS via trusted proxy must set Secure")
		}
	}
	// The dashboard shows the public URL.
	u.c.Jar.SetCookies(mustURL(s.srv.URL), resp.Cookies())
	delete(hdr, "Origin")
	_, body := u.do("GET", "/", nil, hdr)
	if !strings.Contains(body, "https://music.example.org/api/v0.4") {
		t.Fatal("dashboard doesn't show the forwarded host")
	}
}

func mustURL(s string) *url.URL { u, _ := url.Parse(s); return u }
