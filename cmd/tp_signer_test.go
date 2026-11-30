package cmd

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTPSignerAuthAndValidation(t *testing.T) {
	srv := &tpSignerServer{
		tctlBin:   "/bin/false",
		tpConfig:  "/etc/teleport/teleport.yaml",
		m2mSecret: "secret-abc",
	}
	h := srv.Handler()

	// Missing M2M key -> 403
	req1 := httptest.NewRequest(http.MethodPost, "/v1/ensure-user", strings.NewReader(`{"email":"a@b.com","userId":"u12345678"}`))
	w1 := httptest.NewRecorder()
	h.ServeHTTP(w1, req1)
	if w1.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without M2M key, got %d", w1.Code)
	}

	// Invalid email / userId -> 400
	req2 := httptest.NewRequest(http.MethodPost, "/v1/sign-kubeconfig", strings.NewReader(`{"email":"bad-email","userId":"../../evil"}`))
	req2.Header.Set("X-IdliStack-M2M-Key", "secret-abc")
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, req2)
	if w2.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid email/userId, got %d (%s)", w2.Code, w2.Body.String())
	}
}
