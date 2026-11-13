package exams

import (
	"bytes"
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

const gatewayTestKey = "synthetic-exams-only-context-key-0123456789"

func gatewayTestRequest(t *testing.T, body string) (*http.Request, gatewayClaims) {
	t.Helper()
	r := httptest.NewRequest("POST", "http://exams.local/v1/exams/42/attempts/99/vote?mode=current", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer legacy")
	r.Header.Set("Idempotency-Key", "00000000-0000-4000-8000-000000000001")
	r.Header.Set("X-Exam-Confirmation", "confirm-synthetic")
	r.Header.Set("If-None-Match", `"synthetic-state"`)
	now := time.Now().Unix()
	hash := sha256.Sum256([]byte(body))
	c := gatewayClaims{Version: 2, Issuer: "cpm-bff", Audience: "exams", IssuedAt: now, ExpiresAt: now + 30, Method: r.Method, URI: r.URL.RequestURI(), BodyHash: hex.EncodeToString(hash[:]), User: json.RawMessage(`{"id":999,"account_id":12,"role":"examinator","organization_id":7,"division_id":10,"division_ids":[10],"full_name":"Synthetic examiner","organization_admin":false,"permissions":{"exams":{"view":true,"edit":false}},"group_id":null,"role_id":5,"role_name":"Examiner"}`)}
	c.IdempotencyKey, _ = gatewayHeader(r, "Idempotency-Key")
	c.Confirmation, _ = gatewayHeader(r, "X-Exam-Confirmation")
	c.ContentType, _ = gatewayHeader(r, "Content-Type")
	c.IfNoneMatch, _ = gatewayHeader(r, "If-None-Match")
	return r, c
}
func signGatewayTestRaw(r *http.Request, raw []byte) {
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, []byte(gatewayTestKey))
	mac.Write([]byte(encoded))
	r.Header.Set(gatewayContextHeader, encoded)
	r.Header.Set(gatewaySignatureHeader, base64.RawURLEncoding.EncodeToString(mac.Sum(nil)))
}
func signGatewayTest(t *testing.T, r *http.Request, c gatewayClaims) {
	t.Helper()
	raw, e := json.Marshal(c)
	if e != nil {
		t.Fatal(e)
	}
	signGatewayTestRaw(r, raw)
}

func TestGatewayIdentifyUsesVerifiedActorWithoutAuthAndPreservesRawBody(t *testing.T) {
	var calls atomic.Int64
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		t.Error("trusted gateway called Auth")
		http.Error(w, "unavailable", 503)
	}))
	defer auth.Close()
	deps := NewDependencies(ServiceConfig{GatewayKey: gatewayTestKey, AuthURL: auth.URL})
	for _, body := range []string{`{"value":0.5}`, strings.Repeat("x", 2<<20)} {
		r, c := gatewayTestRequest(t, body)
		if len(body) > 1<<20 {
			r.Header.Set("Content-Type", "multipart/form-data; boundary=synthetic")
			c.ContentType, _ = gatewayHeader(r, "Content-Type")
		}
		signGatewayTest(t, r, c)
		actor, err := deps.Identify(r)
		got, _ := io.ReadAll(r.Body)
		if err != nil || actor.AccountID != 12 || actor.ID != 999 || actor.OrganizationID != 7 || actor.DivisionID == nil || *actor.DivisionID != 10 || actor.Role != "examinator" || string(got) != body {
			t.Fatalf("actor/body lost: %+v %v body bytes %d", actor, err, len(got))
		}
	}
	if calls.Load() != 0 {
		t.Fatal("unexpected introspection")
	}
}

func TestGatewayRejectsMalformedOrReboundContextWithoutBearerFallback(t *testing.T) {
	var calls atomic.Int64
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, `{"status":true,"active":true,"user":{"account_id":12,"organization_id":7,"role":"admin","organization_admin":true}}`)
	}))
	defer auth.Close()
	cases := []struct {
		name   string
		claims func(*gatewayClaims)
		wire   func(*http.Request)
		key    string
	}{
		{name: "wrong audience", claims: func(c *gatewayClaims) { c.Audience = "tests" }},
		{name: "old version", claims: func(c *gatewayClaims) { c.Version = 1 }},
		{name: "wrong issuer", claims: func(c *gatewayClaims) { c.Issuer = "browser" }},
		{name: "expired", claims: func(c *gatewayClaims) { c.IssuedAt -= 31; c.ExpiresAt = time.Now().Unix() }},
		{name: "future", claims: func(c *gatewayClaims) { c.IssuedAt += 3; c.ExpiresAt += 3 }},
		{name: "long validity", claims: func(c *gatewayClaims) { c.ExpiresAt++ }},
		{name: "invalid user", claims: func(c *gatewayClaims) {
			c.User = json.RawMessage(`{"account_id":0,"organization_id":7,"role":"examinator"}`)
		}},
		{name: "forged admin flag", claims: func(c *gatewayClaims) {
			c.User = json.RawMessage(`{"account_id":12,"organization_id":7,"role":"examinator","organization_admin":true}`)
		}},
		{name: "unknown role", claims: func(c *gatewayClaims) {
			c.User = json.RawMessage(`{"account_id":12,"organization_id":7,"role":"root"}`)
		}},
		{name: "duplicate user key", claims: func(c *gatewayClaims) {
			c.User = json.RawMessage(`{"account_id":12,"account_id":13,"organization_id":7,"role":"examinator"}`)
		}},
		{name: "case alias user key", claims: func(c *gatewayClaims) {
			c.User = json.RawMessage(`{"ACCOUNT_ID":12,"organization_id":7,"role":"examinator"}`)
		}},
		{name: "duplicate case alias", claims: func(c *gatewayClaims) {
			c.User = json.RawMessage(`{"account_id":12,"ACCOUNT_ID":13,"organization_id":7,"role":"examinator"}`)
		}},
		{name: "permission case alias", claims: func(c *gatewayClaims) {
			c.User = json.RawMessage(`{"account_id":12,"organization_id":7,"role":"staff_admin","permissions":{"exams":{"Edit":true}}}`)
		}},
		{name: "permission duplicate", claims: func(c *gatewayClaims) {
			c.User = json.RawMessage(`{"account_id":12,"organization_id":7,"role":"staff_admin","permissions":{"exams":{"edit":false,"edit":true}}}`)
		}},
		{name: "invalid division", claims: func(c *gatewayClaims) {
			c.User = json.RawMessage(`{"account_id":12,"organization_id":7,"role":"examinator","division_ids":[-1]}`)
		}},
		{name: "duplicate division", claims: func(c *gatewayClaims) {
			c.User = json.RawMessage(`{"account_id":12,"organization_id":7,"role":"examinator","division_ids":[1,1]}`)
		}},
		{name: "wrong method", wire: func(r *http.Request) { r.Method = "PUT" }},
		{name: "wrong path", wire: func(r *http.Request) { r.URL.Path = "/v1/exams/43/attempts/99/vote" }},
		{name: "wrong query", wire: func(r *http.Request) { r.URL.RawQuery = "mode=other" }},
		{name: "wrong body", wire: func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader(`{"value":1}`)) }},
		{name: "wrong key", wire: func(r *http.Request) { r.Header.Set("Idempotency-Key", "00000000-0000-4000-8000-000000000002") }},
		{name: "wrong confirmation", wire: func(r *http.Request) { r.Header.Set("X-Exam-Confirmation", "other") }},
		{name: "wrong content type", wire: func(r *http.Request) { r.Header.Set("Content-Type", "application/octet-stream") }},
		{name: "removed content type", wire: func(r *http.Request) { r.Header.Del("Content-Type") }},
		{name: "wrong conditional", wire: func(r *http.Request) { r.Header.Set("If-None-Match", `"other"`) }},
		{name: "duplicate context", wire: func(r *http.Request) { r.Header.Add(gatewayContextHeader, r.Header.Get(gatewayContextHeader)) }},
		{name: "duplicate signature", wire: func(r *http.Request) { r.Header.Add(gatewaySignatureHeader, r.Header.Get(gatewaySignatureHeader)) }},
		{name: "duplicate idempotency", wire: func(r *http.Request) { r.Header.Add("Idempotency-Key", r.Header.Get("Idempotency-Key")) }},
		{name: "signature absent", wire: func(r *http.Request) { r.Header.Del(gatewaySignatureHeader) }},
		{name: "context absent", wire: func(r *http.Request) { r.Header.Del(gatewayContextHeader) }},
		{name: "invalid signature", wire: func(r *http.Request) { r.Header.Set(gatewaySignatureHeader, strings.Repeat("a", 43)) }},
		{name: "mixed operation", wire: func(r *http.Request) { r.Header.Set(operationGrantHeader, "synthetic") }},
		{name: "unconfigured key", key: "disabled"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, c := gatewayTestRequest(t, `{"value":0.5}`)
			if tc.claims != nil {
				tc.claims(&c)
			}
			signGatewayTest(t, r, c)
			if tc.wire != nil {
				tc.wire(r)
			}
			key := gatewayTestKey
			if tc.key != "" {
				key = ""
			}
			deps := NewDependencies(ServiceConfig{GatewayKey: key, AuthURL: auth.URL})
			_, err := deps.Identify(r)
			api, ok := err.(*APIError)
			if !ok || api.Status != 401 || api.Code != "invalid_gateway_context" {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("malformed assertions reached Auth: %d", calls.Load())
	}
}

func TestGatewayEnvelopeShapeAndBodyBounds(t *testing.T) {
	deps := NewDependencies(ServiceConfig{GatewayKey: gatewayTestKey})
	for _, name := range []string{"unknown field", "duplicate field", "missing null field", "oversized envelope", "deep user", "oversized body"} {
		t.Run(name, func(t *testing.T) {
			r, c := gatewayTestRequest(t, "{}")
			raw, _ := json.Marshal(c)
			switch name {
			case "unknown field":
				raw = append(raw[:len(raw)-1], []byte(`,"unknown":1}`)...)
			case "duplicate field":
				raw = append(raw[:len(raw)-1], []byte(`,"audience":"exams"}`)...)
			case "missing null field":
				var m map[string]any
				json.Unmarshal(raw, &m)
				delete(m, "if_none_match")
				raw, _ = json.Marshal(m)
			case "oversized envelope":
				c.User = json.RawMessage(`{"account_id":12,"organization_id":7,"role":"examinator","full_name":"` + strings.Repeat("a", 17000) + `"}`)
				raw, _ = json.Marshal(c)
			case "deep user":
				c.User = json.RawMessage(strings.Repeat("[", 40) + "0" + strings.Repeat("]", 40))
				raw, _ = json.Marshal(c)
			case "oversized body":
				r.Body = io.NopCloser(io.LimitReader(&gatewayZeroReader{}, gatewayBodyLimit+1))
			}
			signGatewayTestRaw(r, raw)
			if _, handled, err := deps.gatewayActor(r); !handled || err == nil {
				t.Fatal("invalid assertion accepted")
			}
		})
	}
}

type gatewayZeroReader struct{}

func (*gatewayZeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestGatewayAbsentHeadersKeepDirectBearerIntrospection(t *testing.T) {
	var calls atomic.Int64
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "POST" || r.URL.Path != "/v1/auth/introspect" {
			t.Error("wrong auth route")
		}
		io.WriteString(w, `{"status":true,"active":true,"user":{"account_id":12,"organization_id":7,"role":"examinator"}}`)
	}))
	defer auth.Close()
	deps := NewDependencies(ServiceConfig{GatewayKey: gatewayTestKey, AuthURL: auth.URL})
	r := httptest.NewRequest("GET", "/v1/exams", nil)
	r.Header.Set("Authorization", "Bearer legacy")
	actor, err := deps.Identify(r)
	if err != nil || actor.AccountID != 12 || calls.Load() != 1 {
		t.Fatal(actor, err, calls.Load())
	}
}

func TestGatewayAndOperationModeCannotBeCombinedAtHTTPBoundary(t *testing.T) {
	r, c := gatewayTestRequest(t, "{}")
	signGatewayTest(t, r, c)
	r.Header.Set(operationGrantHeader, "synthetic")
	s := &Server{}
	if _, err := s.authorizeOperationRequest(r); err == nil || err.Error() != "invalid_gateway_context" {
		t.Fatalf("mixed trust boundary accepted: %v", err)
	}
}

func TestGatewayAbsentAndEmptyHeaderAreDistinct(t *testing.T) {
	deps := NewDependencies(ServiceConfig{GatewayKey: gatewayTestKey})
	r, c := gatewayTestRequest(t, "{}")
	r.Header.Del("X-Exam-Confirmation")
	c.Confirmation = nil
	signGatewayTest(t, r, c)
	if _, _, err := deps.gatewayActor(r); err != nil {
		t.Fatal(err)
	}
	r, c = gatewayTestRequest(t, "{}")
	r.Header.Del("X-Exam-Confirmation")
	c.Confirmation = nil
	signGatewayTest(t, r, c)
	r.Header["X-Exam-Confirmation"] = []string{""}
	if _, _, err := deps.gatewayActor(r); err == nil {
		t.Fatal("empty header accepted as absent")
	}
	// Raw HTTP method/body parsing must not normalize bytes after signature validation.
	r, c = gatewayTestRequest(t, "{\n  \"value\":0.5\n}")
	signGatewayTest(t, r, c)
	if _, _, err := deps.gatewayActor(r); err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(r.Body)
	if !bytes.Equal(raw, []byte("{\n  \"value\":0.5\n}")) {
		t.Fatal("raw body changed")
	}
}
