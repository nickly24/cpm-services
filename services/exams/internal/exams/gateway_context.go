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
	"reflect"
	"strings"
	"time"
	"unicode/utf8"
)

const gatewayContextHeader = "X-CPM-Gateway-Context"
const gatewaySignatureHeader = "X-CPM-Gateway-Signature"
const gatewayBodyLimit = 18 << 20 // Same bounded raw request limit as the Exams HTTP owner.

type gatewayClaims struct {
	Version        int             `json:"version"`
	Issuer         string          `json:"issuer"`
	Audience       string          `json:"audience"`
	IssuedAt       int64           `json:"issued_at"`
	ExpiresAt      int64           `json:"expires_at"`
	Method         string          `json:"method"`
	URI            string          `json:"uri"`
	BodyHash       string          `json:"body_sha256"`
	User           json.RawMessage `json:"user"`
	IdempotencyKey *string         `json:"idempotency_key"`
	Confirmation   *string         `json:"exam_confirmation"`
	ContentType    *string         `json:"content_type"`
	IfNoneMatch    *string         `json:"if_none_match"`
}

// Mirrors Auth's UserDTO, including fields that Exams does not use for scope.
// AccountID is the identity used by commissions; ID is never substituted for it.
type gatewayUser struct {
	ID                int64                 `json:"id"`
	AccountID         int64                 `json:"account_id"`
	Role              string                `json:"role"`
	FullName          string                `json:"full_name"`
	GroupID           *int64                `json:"group_id"`
	OrganizationID    int64                 `json:"organization_id"`
	DivisionID        *int64                `json:"division_id"`
	DivisionIDs       []int64               `json:"division_ids"`
	OrganizationAdmin bool                  `json:"organization_admin"`
	RoleID            *int64                `json:"role_id"`
	RoleName          string                `json:"role_name"`
	Permissions       map[string]Permission `json:"permissions"`
}

// A nil pointer means absent, while a pointer to "" is a present empty header.
func gatewayHeader(r *http.Request, name string) (*string, bool) {
	var value *string
	for key, values := range r.Header {
		if !strings.EqualFold(key, name) {
			continue
		}
		if value != nil || len(values) != 1 {
			return nil, false
		}
		v := values[0]
		value = &v
	}
	return value, true
}

func gatewayCarrierPresent(r *http.Request) bool {
	for name := range r.Header {
		if strings.EqualFold(name, gatewayContextHeader) || strings.EqualFold(name, gatewaySignatureHeader) {
			return true
		}
	}
	return false
}

func gatewayOperationConflict(r *http.Request) error {
	if gatewayCarrierPresent(r) && operationCarrierPresent(r) {
		return &APIError{401, "invalid_gateway_context"}
	}
	return nil
}

// Invalid or incomplete gateway assertions never fall back to introspection.
// Valid assertions reuse only this request's BFF-verified actor; domain scope
// and mutable attempt membership are still checked by the owner handlers.
func (d *Dependencies) gatewayActor(r *http.Request) (Actor, bool, error) {
	if !gatewayCarrierPresent(r) {
		return Actor{}, false, nil
	}
	invalid := &APIError{401, "invalid_gateway_context"}
	if gatewayOperationConflict(r) != nil {
		return Actor{}, true, invalid
	}
	encoded, ok := gatewayHeader(r, gatewayContextHeader)
	signature, signatureOK := gatewayHeader(r, gatewaySignatureHeader)
	if !ok || !signatureOK || encoded == nil || signature == nil || len(*encoded) > 16384 || len(*signature) != 43 || len(d.Config.GatewayKey) < 32 {
		return Actor{}, true, invalid
	}
	sig, err := base64.RawURLEncoding.DecodeString(*signature)
	mac := hmac.New(sha256.New, []byte(d.Config.GatewayKey))
	mac.Write([]byte(*encoded))
	if err != nil || !hmac.Equal(sig, mac.Sum(nil)) {
		return Actor{}, true, invalid
	}
	raw, err := base64.RawURLEncoding.DecodeString(*encoded)
	var claims gatewayClaims
	if err != nil || !gatewayDecode(raw, &claims) {
		return Actor{}, true, invalid
	}
	// Require every envelope key, including explicit nulls for absent headers.
	var keys map[string]json.RawMessage
	if json.Unmarshal(raw, &keys) != nil || len(keys) != reflect.TypeOf(claims).NumField() {
		return Actor{}, true, invalid
	}
	now := time.Now().UTC().Unix()
	if claims.Version != 2 || claims.Issuer != "cpm-bff" || claims.Audience != "exams" || claims.IssuedAt < now-30 || claims.IssuedAt > now+2 || claims.ExpiresAt <= now || claims.ExpiresAt <= claims.IssuedAt || claims.ExpiresAt-claims.IssuedAt > 30 || claims.Method != r.Method || claims.URI != r.URL.RequestURI() {
		return Actor{}, true, invalid
	}
	for _, binding := range []struct {
		name     string
		expected *string
	}{
		{"Idempotency-Key", claims.IdempotencyKey}, {"X-Exam-Confirmation", claims.Confirmation},
		{"Content-Type", claims.ContentType}, {"If-None-Match", claims.IfNoneMatch},
	} {
		actual, valid := gatewayHeader(r, binding.name)
		if !valid || (actual == nil) != (binding.expected == nil) || actual != nil && *actual != *binding.expected {
			return Actor{}, true, invalid
		}
	}
	var user gatewayUser
	if len(claims.User) > 8192 || !gatewayDecode(claims.User, &user) || user.AccountID < 1 || user.OrganizationID < 1 || user.DivisionID != nil && *user.DivisionID < 1 || user.GroupID != nil && *user.GroupID < 1 || user.RoleID != nil && *user.RoleID < 1 || user.OrganizationAdmin && user.Role != "admin" {
		return Actor{}, true, invalid
	}
	if !oneOf(user.Role, "admin", "staff_admin", "student", "proctor", "supervisor", "examinator") {
		return Actor{}, true, invalid
	}
	seen := map[int64]bool{}
	for _, id := range user.DivisionIDs {
		if id < 1 || seen[id] {
			return Actor{}, true, invalid
		}
		seen[id] = true
	}
	var body []byte
	if r.Body != nil {
		body, err = io.ReadAll(io.LimitReader(r.Body, gatewayBodyLimit+1))
		r.Body.Close()
	}
	if err != nil || len(body) > gatewayBodyLimit {
		return Actor{}, true, invalid
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	hash := sha256.Sum256(body)
	if claims.BodyHash != hex.EncodeToString(hash[:]) {
		return Actor{}, true, invalid
	}
	actor := Actor{ID: user.ID, AccountID: user.AccountID, Role: user.Role, FullName: user.FullName, OrganizationID: user.OrganizationID, DivisionID: user.DivisionID, DivisionIDs: user.DivisionIDs, OrganizationAdmin: user.OrganizationAdmin, Permissions: user.Permissions}
	return actor, true, nil
}

func gatewayDecode(raw []byte, target any) bool {
	if !utf8.Valid(raw) || !gatewayUniqueJSON(raw) || !gatewayExactFields(raw, reflect.TypeOf(target).Elem()) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(target) == nil && d.Decode(new(any)) == io.EOF
}

// encoding/json otherwise accepts case-insensitive struct keys. Permissions
// and identity fields must have their exact contract names at every depth.
func gatewayExactFields(raw json.RawMessage, t reflect.Type) bool {
	if t == reflect.TypeOf(json.RawMessage{}) {
		return true
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return true
	}
	switch t.Kind() {
	case reflect.Struct:
		var values map[string]json.RawMessage
		if json.Unmarshal(raw, &values) != nil || values == nil {
			return false
		}
		allowed := map[string]reflect.Type{}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			allowed[strings.Split(f.Tag.Get("json"), ",")[0]] = f.Type
		}
		for name, value := range values {
			ft, ok := allowed[name]
			if !ok || !gatewayExactFields(value, ft) {
				return false
			}
		}
	case reflect.Map:
		var values map[string]json.RawMessage
		if json.Unmarshal(raw, &values) != nil || values == nil {
			return false
		}
		for _, value := range values {
			if !gatewayExactFields(value, t.Elem()) {
				return false
			}
		}
	case reflect.Slice:
		var values []json.RawMessage
		if json.Unmarshal(raw, &values) != nil {
			return false
		}
		for _, value := range values {
			if !gatewayExactFields(value, t.Elem()) {
				return false
			}
		}
	}
	return true
}

func gatewayUniqueJSON(raw []byte) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	var value func(int) bool
	value = func(depth int) bool {
		if depth > 32 {
			return false
		}
		token, err := d.Token()
		if err != nil {
			return false
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return true
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for d.More() {
				key, err := d.Token()
				if err != nil {
					return false
				}
				name, ok := key.(string)
				name = strings.ToLower(name)
				if !ok || seen[name] {
					return false
				}
				seen[name] = true
				if !value(depth + 1) {
					return false
				}
			}
			end, err := d.Token()
			return err == nil && end == json.Delim('}')
		case '[':
			for d.More() {
				if !value(depth + 1) {
					return false
				}
			}
			end, err := d.Token()
			return err == nil && end == json.Delim(']')
		}
		return false
	}
	if !value(0) {
		return false
	}
	_, err := d.Token()
	return err == io.EOF
}
