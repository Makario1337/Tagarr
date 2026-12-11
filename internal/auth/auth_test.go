package auth

import (
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestPasswordRoundTrip(t *testing.T) {
	h, err := HashPassword("correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Fatalf("unexpected hash format %q", h)
	}
	if ok, err := VerifyPassword(h, "correct horse"); !ok || err != nil {
		t.Fatalf("verify good: %v %v", ok, err)
	}
	if ok, _ := VerifyPassword(h, "correct horsE"); ok {
		t.Fatal("wrong password accepted")
	}
	h2, _ := HashPassword("correct horse")
	if h == h2 {
		t.Fatal("salt not random")
	}
	for _, bad := range []string{"", "$2a$10$abc", "$argon2id$v=19$m=0,t=1,p=1$AAAA$AAAA", "$argon2id$v=19$m=1,t=1,p=1$!!$AAAA"} {
		if ok, err := VerifyPassword(bad, "x"); ok || err == nil {
			t.Errorf("hash %q: ok=%v err=%v", bad, ok, err)
		}
	}
}

func TestTokens(t *testing.T) {
	a, b := RandomToken(32), RandomToken(32)
	if len(a) != 64 || a == b {
		t.Fatal("bad random token")
	}
	if HashToken(a) == a || len(HashToken(a)) != 64 {
		t.Fatal("bad token hash")
	}
	if !Equal("abc", "abc") || Equal("abc", "abd") || Equal("abc", "ab") {
		t.Fatal("Equal")
	}
}

func TestLoginLimiter(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	l := NewLoginLimiter()
	l.Now = func() time.Time { return now }
	l.MaxPerIP, l.MaxPerUser = 4, 3

	for i := 0; i < 3; i++ {
		if ok, _ := l.Allowed("1.1.1.1", "admin"); !ok {
			t.Fatalf("attempt %d blocked early", i)
		}
		l.Fail("1.1.1.1", "admin")
	}
	ok, wait := l.Allowed("1.1.1.1", "admin")
	if ok || wait != 15*time.Minute {
		t.Fatalf("user should be blocked for 15m, got %v %v", ok, wait)
	}
	// The same user from another address is blocked too (per-user limit) ...
	if ok, _ := l.Allowed("2.2.2.2", "ADMIN"); ok {
		t.Fatal("per-user limit not case-insensitive")
	}
	// ... but another user from the first address still has one attempt left (per-IP limit 4).
	if ok, _ := l.Allowed("1.1.1.1", "bob"); !ok {
		t.Fatal("per-IP limit hit too early")
	}
	l.Fail("1.1.1.1", "bob")
	if ok, _ := l.Allowed("1.1.1.1", "carol"); ok {
		t.Fatal("per-IP limit not enforced")
	}
	// The window slides.
	now = now.Add(15*time.Minute + time.Second)
	if ok, _ := l.Allowed("1.1.1.1", "admin"); !ok {
		t.Fatal("block did not expire")
	}
	// Success resets.
	l.Fail("3.3.3.3", "dave")
	l.Fail("3.3.3.3", "dave")
	l.Success("3.3.3.3", "dave")
	l.Fail("3.3.3.3", "dave")
	l.Fail("3.3.3.3", "dave")
	if ok, _ := l.Allowed("3.3.3.3", "dave"); !ok {
		t.Fatal("success did not reset failures")
	}
	l.Prune()
}

func TestClientAddr(t *testing.T) {
	ps, err := ParseProxies([]string{"172.16.0.0/12", "10.0.0.5"})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		remote, xff, want string
	}{
		{"8.8.8.8:1234", "10.1.1.1", "8.8.8.8"},                     // untrusted peer: XFF ignored
		{"172.18.0.2:1234", "203.0.113.9", "203.0.113.9"},           // trusted proxy
		{"172.18.0.2:1234", "10.1.1.1, 203.0.113.9", "203.0.113.9"}, // rightmost untrusted hop wins (spoofed left part ignored)
		{"172.18.0.2:1234", "203.0.113.9, 10.0.0.5", "203.0.113.9"}, // skip trusted hops
		{"172.18.0.2:1234", "garbage", "172.18.0.2"},
		{"[::ffff:192.168.1.4]:80", "", "192.168.1.4"}, // IPv4-mapped is unmapped
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.remote
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if got := ps.ClientIP(r); got != c.want {
			t.Errorf("%s / %q: got %s want %s", c.remote, c.xff, got, c.want)
		}
	}

	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "8.8.8.8:1"
	r.Header.Set("X-Forwarded-Proto", "https")
	if ps.IsHTTPS(r) {
		t.Error("X-Forwarded-Proto trusted from untrusted peer")
	}
	r.Host = "tagarr:8689"
	r.Header.Set("X-Forwarded-Host", "music.example.org")
	if got := ps.Host(r); got != "tagarr:8689" {
		t.Errorf("X-Forwarded-Host trusted from untrusted peer: %s", got)
	}
	r.RemoteAddr = "172.20.0.1:1"
	if !ps.IsHTTPS(r) {
		t.Error("X-Forwarded-Proto from trusted proxy ignored")
	}
	if got := ps.Host(r); got != "music.example.org" {
		t.Errorf("X-Forwarded-Host from trusted proxy ignored: %s", got)
	}
}

func TestIsLAN(t *testing.T) {
	for s, want := range map[string]bool{
		"127.0.0.1": true, "::1": true, "10.2.3.4": true, "172.17.0.1": true, "192.168.0.10": true,
		"fd00::1": true, "fe80::1": true, "::ffff:10.0.0.1": true, "169.254.1.1": true,
		"8.8.8.8": false, "172.32.0.1": false, "2001:db8::1": false, "100.64.0.1": false,
	} {
		if got := IsLAN(netip.MustParseAddr(s)); got != want {
			t.Errorf("%s: got %v", s, got)
		}
	}
}
