package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPasswordVerify(t *testing.T) {
	hash, err := GenerateHash("hunter2")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	h, err := New(hash, "", "unit-secret")
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	if !h.VerifyPassword("hunter2") {
		t.Fatal("correct password rejected")
	}
	if h.VerifyPassword("wrong") {
		t.Fatal("wrong password accepted")
	}
	p, err := New("", "plainpw", "unit-secret")
	if err != nil {
		t.Fatalf("new plain: %v", err)
	}
	if !p.VerifyPassword("plainpw") || p.VerifyPassword("other") {
		t.Fatal("plain comparison broken")
	}
	if _, err := New("", "", "s"); err == nil {
		t.Fatal("missing password should error")
	}
	if _, err := New("h", "p", ""); err == nil {
		t.Fatal("missing secret should error")
	}
}

func TestTokenLifecycle(t *testing.T) {
	h, _ := New("", "pw", "unit-secret")
	now := time.Now()
	tok := h.Token(now)
	if !h.VerifyToken(tok, now) {
		t.Fatal("fresh token rejected")
	}
	if h.VerifyToken(tok, now.Add(25*time.Hour)) {
		t.Fatal("expired token accepted")
	}
	if h.VerifyToken(tok+".tampered", now) {
		t.Fatal("forged signature accepted")
	}
	other, _ := New("", "pw", "different-secret")
	if other.VerifyToken(tok, now) {
		t.Fatal("token from another secret accepted")
	}
}

func TestRequireAdminRedirectsAndAdmits(t *testing.T) {
	h, _ := New("", "pw", "unit-secret")
	called := false
	guarded := h.RequireAdmin(func(w http.ResponseWriter, r *http.Request) { called = true })

	r := httptest.NewRequest(http.MethodGet, "/hattna", nil)
	w := httptest.NewRecorder()
	guarded(w, r)
	if called || w.Code != http.StatusSeeOther {
		t.Fatalf("unauthenticated: called=%v code=%d", called, w.Code)
	}

	r = httptest.NewRequest(http.MethodGet, "/hattna", nil)
	r.AddCookie(&http.Cookie{Name: CookieName, Value: h.Token(time.Now())})
	w = httptest.NewRecorder()
	guarded(w, r)
	if !called || w.Code != http.StatusOK {
		t.Fatalf("authenticated: called=%v code=%d", called, w.Code)
	}
}
