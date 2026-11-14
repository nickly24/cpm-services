package bff

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestExamsGatewayV2CoversJSONMultipartAndTemplateWithOneEntryAuth(t *testing.T) {
	key := strings.Repeat("synthetic-exams-key", 3)
	var authCalls, ownerCalls atomic.Int64
	waiting := make(chan struct{})
	release := make(chan struct{})
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := map[string]any{"id": 99, "account_id": 12, "organization_id": 7, "division_id": 10, "division_ids": []int64{10}, "role": "staff_admin", "permissions": map[string]any{"exams": map[string]bool{"view": true, "edit": true}, "upload": map[string]bool{"view": true, "edit": true}}}
		if r.URL.Path == "/v1/auth/login" {
			json.NewEncoder(w).Encode(map[string]any{"status": true, "user": user, "organizations": []any{}, "access_token": "access", "refresh_token": "refresh", "expires_in": 900})
			return
		}
		if r.URL.Path != "/v1/auth/me" || r.Header.Get("Authorization") != "Bearer access" {
			t.Error("unexpected auth", r.URL.Path)
		}
		authCalls.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"status": true, "user": user, "organizations": []any{}})
	}))
	defer auth.Close()
	owner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ownerCalls.Add(1)
		encoded := r.Header.Get("X-CPM-Gateway-Context")
		raw, err := base64.RawURLEncoding.DecodeString(encoded)
		if err != nil {
			t.Error(err)
		}
		var c examsGatewayClaims
		if json.Unmarshal(raw, &c) != nil {
			t.Error("invalid claims")
		}
		mac := hmac.New(sha256.New, []byte(key))
		mac.Write([]byte(encoded))
		sig, _ := base64.RawURLEncoding.DecodeString(r.Header.Get("X-CPM-Gateway-Signature"))
		body, _ := io.ReadAll(r.Body)
		hash := sha256.Sum256(body)
		now := time.Now().Unix()
		if !hmac.Equal(sig, mac.Sum(nil)) || c.Version != 2 || c.Issuer != "cpm-bff" || c.Audience != "exams" || c.Method != r.Method || c.URI != r.URL.RequestURI() || c.BodyHash != hex.EncodeToString(hash[:]) || c.ExpiresAt-c.IssuedAt != 30 || c.ExpiresAt <= now {
			t.Errorf("unbound claims: %+v", c)
		}
		var user struct {
			AccountID int64  `json:"account_id"`
			Role      string `json:"role"`
		}
		json.Unmarshal(c.User, &user)
		if user.AccountID != 12 || user.Role != "staff_admin" || r.Header.Get("Authorization") != "Bearer access" || r.Header.Get("X-Service-Key") != "" {
			t.Error("browser identity or secret forwarded")
		}
		for _, b := range []struct {
			name  string
			value *string
		}{{"Idempotency-Key", c.IdempotencyKey}, {"X-Exam-Confirmation", c.Confirmation}, {"Content-Type", c.ContentType}, {"If-None-Match", c.IfNoneMatch}} {
			actual, err := gatewayHeader(r, b.name)
			if err != nil || (actual == nil) != (b.value == nil) || actual != nil && *actual != *b.value {
				t.Error("unbound header", b.name)
			}
		}
		if strings.HasSuffix(r.URL.Path, "/state") && r.URL.Query().Get("since_state_version") == "4" {
			if q := r.URL.Query(); q.Get("since_state_version") != "4" || q.Get("since_ov_revision") != "0" || q.Get("since_workspace_revision") != "1/2/3" {
				t.Errorf("long poll cursor changed: %v", q)
			}
		}
		if r.URL.Query().Get("since_state_version") == "5" {
			close(waiting)
			<-release
		}
		if strings.HasSuffix(r.URL.Path, "/template") {
			w.Header().Set("Content-Type", xlsxType)
			io.WriteString(w, "PK\x03\x04synthetic-template")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"status":true,"data":{}}`)
	}))
	defer owner.Close()
	s := New(Config{Auth: auth.URL, Exams: owner.URL, ExamsGatewayKey: key, Origin: "http://127.0.0.1:3001"})
	defer s.Close()
	call := func(method, path, body, contentType, rev string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Origin", s.config.Origin)
		r.Header.Set("X-CPM-Request", "1")
		r.Header.Set("X-CPM-Context", rev)
		if contentType != "" {
			r.Header.Set("Content-Type", contentType)
		}
		if method != "GET" {
			r.Header.Set("Idempotency-Key", "00000000-0000-4000-8000-000000000001")
			r.Header.Set("X-Exam-Confirmation", "synthetic-confirmation")
		}
		r.Header.Set("X-CPM-Gateway-Context", "forged")
		r.Header.Set("X-CPM-Gateway-Signature", "forged")
		r.Header.Set("X-Service-Key", "forged")
		r.Header.Set("Authorization", "Bearer forged")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	login := call("POST", "/bff/auth/login", "{}", "application/json", "", nil)
	if login.Code != 200 {
		t.Fatal(login.Code, login.Body.String())
	}
	var identity struct {
		Revision string `json:"context_revision"`
	}
	json.Unmarshal(login.Body.Bytes(), &identity)
	cookie := login.Result().Cookies()[0]
	cases := []struct{ method, path, body, contentType string }{
		{"POST", "/bff/exams/42/attempts/99/ov", `{"expected_ov_revision":0,"ov_status":"remarks","ov_comment":"Synthetic"}`, "application/json"},
		{"POST", "/bff/exams/42/imports/questions", "--synthetic\r\nraw bytes\r\n--synthetic--\r\n", "multipart/form-data; boundary=synthetic"},
		{"GET", "/bff/exams/42/imports/questions/template", "", ""},
		{"GET", "/bff/exams/42/attempts/99/state", "", ""},
		{"GET", "/bff/exams/42/attempts/99/state?since_state_version=4&since_ov_revision=0&since_workspace_revision=1%2F2%2F3", "", ""},
		{"GET", "/bff/exams/42/attempts/99/workspace", "", ""},
	}
	for i, tc := range cases {
		w := call(tc.method, tc.path, tc.body, tc.contentType, identity.Revision, cookie)
		if w.Code != 200 || authCalls.Load() != int64(i+1) || ownerCalls.Load() != int64(i+1) {
			t.Fatalf("%s: %d %s auth=%d owner=%d", tc.path, w.Code, w.Body.String(), authCalls.Load(), ownerCalls.Load())
		}
	}
	// A parked read must neither delay a context switch nor deliver its response
	// after the switch. Use the session store directly to simulate the switch.
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- call("GET", "/bff/exams/42/attempts/99/state?since_state_version=5&since_ov_revision=0", "", "", identity.Revision, cookie)
	}()
	defer close(release)
	select {
	case <-waiting:
	case <-time.After(time.Second):
		t.Fatal("wait did not reach Exams")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	lease, err := s.store.Acquire(ctx, cookie.Value, true)
	if err != nil {
		t.Fatal("parked state held session lease", err)
	}
	lease.value.revision = "switched-context"
	err = lease.save(ctx, lease.value)
	lease.Release()
	if err != nil {
		t.Fatal(err)
	}
	// Unpark the upstream call after the session switch.
	release <- struct{}{}
	select {
	case result := <-done:
		if result.Code != 409 || !strings.Contains(result.Body.String(), "context_changed") {
			t.Fatal(result.Code, result.Body.String())
		}
	case <-time.After(time.Second):
		t.Fatal("parked read did not finish")
	}

}

func TestExamsGatewayCannotSignWithoutLiveIdentityOrAmbiguousHeaders(t *testing.T) {
	s := New(Config{Exams: "http://exams.local", ExamsGatewayKey: strings.Repeat("e", 32)})
	defer s.Close()
	r := httptest.NewRequest("POST", s.config.Exams+"/v1/exams/1/attempts/2/ov", nil)
	if err := s.attachGatewayContext(r, nil); err == nil {
		t.Fatal("signed without live actor")
	}
	r = r.WithContext(withGatewayIdentity(r.Context(), json.RawMessage(`{"account_id":1,"organization_id":1,"role":"examinator"}`)))
	r.Header.Add("Idempotency-Key", "a")
	r.Header.Add("Idempotency-Key", "b")
	if err := s.attachGatewayContext(r, nil); err == nil {
		t.Fatal("signed ambiguous key")
	}
	s.config.ExamsGatewayKey = ""
	if err := s.attachGatewayContext(r, nil); err != nil {
		t.Fatal("disabled key broke legacy route", err)
	}
}

func TestExamsGatewayConfigurationDistinctAndOptional(t *testing.T) {
	t.Setenv("APP_ENV", "")
	for name, value := range map[string]string{"BFF_TESTS_CONTEXT_KEY": strings.Repeat("t", 32), "BFF_HOMEWORK_CONTEXT_KEY": strings.Repeat("h", 32), "BFF_ATTENDANCE_CONTEXT_KEY": strings.Repeat("a", 32), "AUTH_INTERNAL_KEY": strings.Repeat("s", 32), "AUTH_OPERATIONS_EXAMS_KEY": strings.Repeat("o", 32), "EXAMS_OPERATIONS_DELIVERY_KEY": strings.Repeat("d", 32), "EXAMS_SERVICE_KEY": strings.Repeat("e", 32)} {
		t.Setenv(name, value)
	}
	for _, tc := range []struct {
		key   string
		valid bool
	}{{"", true}, {"short", false}, {strings.Repeat("t", 32), false}, {strings.Repeat("h", 32), false}, {strings.Repeat("a", 32), false}, {strings.Repeat("s", 32), false}, {strings.Repeat("o", 32), false}, {strings.Repeat("d", 32), false}, {strings.Repeat("e", 32), false}, {strings.Repeat("x", 32), true}} {
		t.Setenv("BFF_EXAMS_CONTEXT_KEY", tc.key)
		config, _, err := LoadConfig()
		if (err == nil) != tc.valid || err == nil && config.ExamsGatewayKey != tc.key {
			t.Fatal("Exams configuration validation", err)
		}
	}
}

func TestExamsAttemptExtrasAllowlist(t *testing.T) {
	for _, tc := range []struct {
		method, tail string
		allowed      bool
	}{{"GET", "1/attempts/2/state", true}, {"GET", "1/attempts/2/workspace", true}, {"POST", "1/attempts/2/ov", true}, {"PUT", "1/attempts/2/ov", false}, {"POST", "1/attempts/2/state", false}, {"GET", "1/attempts/0/state", false}, {"GET", "1/attempts/2/state/internal", false}, {"GET", "../internal/exams/state", false}} {
		if (examsRoute(tc.method, tc.tail) != "") != tc.allowed {
			t.Error(tc)
		}
	}
}
