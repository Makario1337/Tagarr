package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"time"

	"tagarr/internal/store"
)

// A trusted-browser cookie marks a browser that has logged in before. Failed logins from it count against that
// browser only, so a stranger failing logins as your username (or from the same address) can't lock you out of
// browsers you already use. It is signed with the user's ID and password hash: changing the password revokes it
// everywhere.
const (
	deviceCookie = "tagarr_device"
	deviceTTL    = 400 * 24 * time.Hour // the longest browsers keep a cookie
)

func (s *Server) deviceToken(u *store.User) string {
	m := hmac.New(sha256.New, s.Opts.DeviceKey)
	m.Write([]byte("device\x00" + strconv.FormatInt(u.ID, 10) + "\x00" + u.PasswordHash))
	return hex.EncodeToString(m.Sum(nil))
}

// trustedDevice reports whether the request carries u's trusted-browser cookie.
func (s *Server) trustedDevice(r *http.Request, u *store.User) bool {
	if u == nil {
		return false
	}
	ck, err := r.Cookie(deviceCookie)
	return err == nil && hmac.Equal([]byte(ck.Value), []byte(s.deviceToken(u)))
}

func (s *Server) trustDevice(w http.ResponseWriter, r *http.Request, u *store.User) {
	s.setCookie(w, r, deviceCookie, s.deviceToken(u), deviceTTL, http.SameSiteStrictMode)
}

// limitKeys picks what failed logins count against: the client address and the username, or, from a trusted
// browser, only that browser.
func (s *Server) limitKeys(r *http.Request, u *store.User, username string) (ip, user string) {
	if s.trustedDevice(r, u) {
		ck, _ := r.Cookie(deviceCookie)
		return "device:" + ck.Value[:16], ""
	}
	return s.Opts.Proxies.ClientIP(r), username
}
