package server

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"tagarr/internal/auth"
	"tagarr/internal/store"
)

const (
	sessionCookie = "tagarr_session"
	preCSRFCookie = "tagarr_csrf" // double-submit token for the login and setup forms (no session yet)
	sessionTTL    = 30 * 24 * time.Hour
	csrfField     = "_csrf"
	csrfHeader    = "X-CSRF-Token"
)

type userCtxKey struct{}

// current is the logged-in user of a UI request.
type current struct {
	User      *store.User
	Session   *store.Session
	TokenHash string
}

func currentUser(r *http.Request) *current {
	c, _ := r.Context().Value(userCtxKey{}).(*current)
	return c
}

func (s *Server) setCookie(w http.ResponseWriter, r *http.Request, name, value string, maxAge time.Duration, sameSite http.SameSite) {
	c := &http.Cookie{
		Name: name, Value: value, Path: "/", HttpOnly: true, SameSite: sameSite,
		// Secure only over HTTPS: a Secure cookie set over plain http (e.g. http://nas:8689) would be dropped
		// by the browser and the login would loop.
		Secure: !s.Opts.InsecureCookies && s.Opts.Proxies.IsHTTPS(r),
	}
	if maxAge < 0 {
		c.MaxAge = -1
	} else {
		c.MaxAge = int(maxAge / time.Second)
	}
	http.SetCookie(w, c)
}

// loadSession resolves the session cookie (nil if absent, unknown or expired).
func (s *Server) loadSession(r *http.Request) *current {
	ck, err := r.Cookie(sessionCookie)
	if err != nil || ck.Value == "" || len(ck.Value) > 128 {
		return nil
	}
	th := auth.HashToken(ck.Value)
	sess, err := s.Store.GetSession(r.Context(), th)
	if err != nil || sess == nil {
		return nil
	}
	u, err := s.Store.UserByID(r.Context(), sess.UserID)
	if err != nil || u == nil {
		return nil
	}
	return &current{User: u, Session: sess, TokenHash: th}
}

func (s *Server) startSession(ctx context.Context, w http.ResponseWriter, r *http.Request, userID int64) error {
	tok := auth.RandomToken(32)
	sess := store.Session{TokenHash: auth.HashToken(tok), UserID: userID, CSRF: auth.RandomToken(32),
		ExpiresAt: time.Now().Add(sessionTTL).Unix()}
	if err := s.Store.CreateSession(ctx, sess, s.Opts.Proxies.ClientIP(r)+" "+shortUA(r.UserAgent())); err != nil {
		return err
	}
	s.setCookie(w, r, sessionCookie, tok, sessionTTL, http.SameSiteLaxMode)
	s.setCookie(w, r, preCSRFCookie, "", -1, http.SameSiteStrictMode)
	return nil
}

// requireUser protects UI routes: no account yet -> setup, no session -> login.
func (s *Server) requireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := s.loadSession(r)
		if cur == nil {
			target := "/login"
			if n, err := s.Store.UserCount(r.Context()); err == nil && n == 0 {
				target = "/setup"
			} else if next := loginNext(r); next != "" {
				target += "?next=" + url.QueryEscape(next)
			}
			redirect(w, r, target)
			return
		}
		// Sliding expiry, written at most once an hour.
		if time.Since(time.Unix(cur.Session.LastSeenAt, 0)) > time.Hour {
			_ = s.Store.TouchSession(r.Context(), cur.TokenHash, time.Now().Add(sessionTTL).Unix())
			if ck, err := r.Cookie(sessionCookie); err == nil {
				s.setCookie(w, r, sessionCookie, ck.Value, sessionTTL, http.SameSiteLaxMode)
			}
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userCtxKey{}, cur)))
	})
}

// loginNext is where to return after logging in: the page asked for, or for an HTMX request (a live counter
// polling after the session ended) the page it came from, never the fragment URL.
func loginNext(r *http.Request) string {
	next := r.URL.RequestURI()
	if r.Header.Get("HX-Request") == "true" {
		u, err := url.Parse(r.Header.Get("HX-Current-URL"))
		if err != nil || u.Path == "" {
			return ""
		}
		next = u.RequestURI()
	} else if r.Method != http.MethodGet {
		return ""
	}
	if next = safeNext(next); next == "/" || strings.HasPrefix(next, "/partials/") {
		return ""
	}
	return next
}

// redirect works for normal and HTMX requests.
func redirect(w http.ResponseWriter, r *http.Request, target string) {
	if r.Header.Get("HX-Request") == "true" {
		w.Header().Set("HX-Redirect", target)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// safeNext only allows local paths as post-login targets (no open redirects).
func safeNext(n string) string {
	if n == "" || !strings.HasPrefix(n, "/") || strings.HasPrefix(n, "//") || strings.HasPrefix(n, "/\\") {
		return "/"
	}
	return n
}

// csrfToken returns the token forms must carry: the session's, or (logged out) the double-submit cookie's,
// creating it when needed.
func (s *Server) csrfToken(w http.ResponseWriter, r *http.Request) string {
	if cur := currentUser(r); cur != nil {
		return cur.Session.CSRF
	}
	if ck, err := r.Cookie(preCSRFCookie); err == nil && len(ck.Value) == 64 {
		return ck.Value
	}
	tok := auth.RandomToken(32)
	s.setCookie(w, r, preCSRFCookie, tok, 2*time.Hour, http.SameSiteStrictMode)
	return tok
}

// checkCSRF guards state-changing UI requests: same-origin check plus a synchronizer token (session) or
// double-submit token (login/setup).
func (s *Server) checkCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		if o := r.Header.Get("Origin"); o != "" && o != "null" {
			if u, err := url.Parse(o); err != nil || !strings.EqualFold(u.Host, s.Opts.Proxies.Host(r)) {
				http.Error(w, "cross-origin request rejected", http.StatusForbidden)
				return
			}
		}
		got := r.Header.Get(csrfHeader)
		if got == "" {
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			got = r.PostFormValue(csrfField)
		}
		want := ""
		if cur := currentUser(r); cur != nil {
			want = cur.Session.CSRF
		} else if ck, err := r.Cookie(preCSRFCookie); err == nil {
			want = ck.Value
		}
		if want == "" || !auth.Equal(got, want) {
			http.Error(w, "invalid or missing CSRF token, reload the page and try again", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// securityHeaders for UI pages. img-src allows any http(s) origin: images are shown straight from their
// upstream URLs (Tagarr never downloads or proxies them).
func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		if s.Opts.Proxies.IsHTTPS(r) {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=()")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' https: http: data:; style-src 'self'; script-src 'self'; "+
			"connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'; object-src 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}
