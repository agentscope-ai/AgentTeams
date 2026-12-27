package identity

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testCodec(t *testing.T) *Codec {
	t.Helper()
	c, err := NewCodec("test-secret")
	if err != nil {
		t.Fatalf("NewCodec: %v", err)
	}
	return c
}

func TestCodecIssueVerifyRoundTrip(t *testing.T) {
	c := testCodec(t)
	token, err := c.Issue(Claims{Subject: "subject:admin", Username: "admin", Role: "admin", Kind: "admin", Expires: time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if !IsSubjectToken(token) {
		t.Fatalf("token %q missing at1. prefix", token)
	}
	claims, err := c.Verify(token)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if claims.Username != "admin" || claims.Role != "admin" || claims.Subject != "subject:admin" {
		t.Fatalf("claims mismatch: %+v", claims)
	}
}

func TestCodecRejectsTamperAndExpiry(t *testing.T) {
	c := testCodec(t)
	token, err := c.Issue(Claims{Subject: "subject:admin", Username: "admin", Role: "admin", Expires: time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if _, err := c.Verify(token + "x"); err == nil {
		t.Fatal("tampered signature accepted")
	}
	expired, err := c.Issue(Claims{Subject: "subject:admin", Username: "admin", Role: "admin", Expires: time.Now().Add(-time.Hour).Unix()})
	if err != nil {
		t.Fatalf("Issue expired: %v", err)
	}
	if _, err := c.Verify(expired); err == nil {
		t.Fatal("expired token accepted")
	}
	other, _ := NewCodec("other-secret")
	if _, err := other.Verify(token); err == nil {
		t.Fatal("token verified under wrong secret")
	}
	if _, err := c.Verify("not-a-token"); err == nil {
		t.Fatal("malformed token accepted")
	}
}

func TestVerifyHTTP(t *testing.T) {
	c := testCodec(t)
	h := &Handler{Codec: c}
	token, err := c.Issue(Claims{Subject: "subject:worker1", Username: "worker1", Role: "worker", Expires: time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/identity/verify", strings.NewReader(`{"token":"`+token+`"}`))
	h.VerifyHTTP()(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("verify status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var vr VerifyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &vr); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if vr.Username != "worker1" || vr.Role != "worker" {
		t.Fatalf("verify response mismatch: %+v", vr)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/internal/v1/identity/verify", strings.NewReader(`{"token":"bad"}`))
	h.VerifyHTTP()(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad token status = %d, want 401", rec.Code)
	}
}

func TestIssueHTTP(t *testing.T) {
	h := &Handler{Codec: testCodec(t)}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/identity/token", strings.NewReader(`{"username":"admin","role":"admin","ttl_seconds":3600}`))
	h.IssueHTTP()(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("issue status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var ir IssueResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &ir); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if ir.Token == "" || !IsSubjectToken(ir.Token) {
		t.Fatalf("issued token missing at1. prefix: %q", ir.Token)
	}
	claims, err := h.Codec.Verify(ir.Token)
	if err != nil {
		t.Fatalf("issued token does not verify: %v", err)
	}
	if claims.Username != "admin" || claims.Role != "admin" {
		t.Fatalf("issued claims mismatch: %+v", claims)
	}
}

func TestHandlerWithoutCodecReturns503(t *testing.T) {
	h := &Handler{}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/identity/verify", strings.NewReader(`{"token":"at1.x.y"}`))
	h.VerifyHTTP()(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("no-codec verify status = %d, want 503", rec.Code)
	}
}
