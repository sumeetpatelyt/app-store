// Package auth implements single-admin session handling: a bcrypt password
// hash (or plaintext env fallback) and an HMAC-signed cookie token.
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// CookieName is the admin session cookie name.
const CookieName = "kstore_admin"

// Auth holds admin credentials and the session signing secret.
type Auth struct {
	hash   string
	plain  string
	secret []byte
	maxAge time.Duration
}

// New builds an Auth. Prefer hash (ADMIN_PASSWORD_HASH); plain is a documented
// fallback compared in constant time so secrets never appear in logs.
func New(hash, plain, secret string) (*Auth, error) {
	if hash == "" && plain == "" {
		return nil, errors.New("auth: no admin password configured (set ADMIN_PASSWORD_HASH or ADMIN_PASSWORD)")
	}
	if secret == "" {
		return nil, errors.New("auth: SESSION_SECRET must be set")
	}
	return &Auth{hash: hash, plain: plain, secret: []byte(secret), maxAge: 24 * time.Hour}, nil
}

// GenerateHash is the bcrypt helper used by the `hashpass` CLI subcommand.
func GenerateHash(password string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	return string(b), err
}

// VerifyPassword checks a submitted password against the configured secret.
func (a *Auth) VerifyPassword(pw string) bool {
	if a.hash != "" {
		return bcrypt.CompareHashAndPassword([]byte(a.hash), []byte(pw)) == nil
	}
	return subtle.ConstantTimeCompare([]byte(a.plain), []byte(pw)) == 1
}

func (a *Auth) sign(payload string) string {
	m := hmac.New(sha256.New, a.secret)
	m.Write([]byte(payload))
	return hex.EncodeToString(m.Sum(nil))
}

// Token issues a session token valid until now+maxAge.
func (a *Auth) Token(now time.Time) string {
	payload := "admin|" + strconv.FormatInt(now.Add(a.maxAge).Unix(), 10)
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + a.sign(payload)
}

// VerifyToken validates a session token issued by Token.
func (a *Auth) VerifyToken(tok string, now time.Time) bool {
	parts := strings.SplitN(tok, ".", 2)
	if len(parts) != 2 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return false
	}
	payload := string(raw)
	rest, ok := strings.CutPrefix(payload, "admin|")
	if !ok {
		return false
	}
	exp, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || now.Unix() >= exp {
		return false
	}
	want := a.sign(payload)
	if len(want) != len(parts[1]) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(want), []byte(parts[1])) == 1
}

// IsAdmin reports whether the request carries a valid session.
func (a *Auth) IsAdmin(r *http.Request) bool {
	c, err := r.Cookie(CookieName)
	if err != nil {
		return false
	}
	return a.VerifyToken(c.Value, time.Now())
}

// SetSessionCookie writes the admin session cookie.
// MaxAge is set to match the token's expiry so the browser persists the
// cookie across restarts instead of dropping it at session end.
func (a *Auth) SetSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    a.Token(time.Now()),
		Path:     "/",
		MaxAge:   int(a.maxAge.Seconds()),
		HttpOnly: true,
		Secure:   r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
		SameSite: http.SameSiteLaxMode,
	})
}

// ClearSessionCookie expires the admin session cookie.
func (a *Auth) ClearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// RequireAdmin gates a handler behind a valid session.
func (a *Auth) RequireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.IsAdmin(r) {
			http.Redirect(w, r, "/hattna/login", http.StatusSeeOther)
			return
		}
		next(w, r)
	}
}

// RandomSecret returns a hex secret suitable for SESSION_SECRET.
func RandomSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("auth: random secret: %w", err)
	}
	return hex.EncodeToString(b), nil
}
