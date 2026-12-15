package bff

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestRatingOpenAPIPublicBoundary(t *testing.T) {
	var spec struct {
		Paths map[string]map[string]json.RawMessage
	}
	if err := json.Unmarshal(openAPI, &spec); err != nil {
		t.Fatal(err)
	}
	count := 0
	for path, methods := range spec.Paths {
		if !strings.HasPrefix(path, "/bff/ratings/") {
			continue
		}
		concrete := strings.ReplaceAll(path, "{job}", "12345678-abcd-4321-abcd-123456789abc")
		concrete = strings.ReplaceAll(concrete, "{account}", "9")
		for method := range methods {
			count++
			if ratingsRoute(strings.ToUpper(method), strings.TrimPrefix(concrete, "/bff/ratings/")) == "" {
				t.Fatalf("unroutable documented method %s %s", method, path)
			}
		}
	}
	if count != 12 {
		t.Fatalf("unexpected public methods: %d", count)
	}
	if strings.Contains(string(openAPI), "/internal/ratings") {
		t.Fatal("internal calculation input/callback exposed")
	}
	for _, route := range []struct{ method, path string }{
		{"POST", "accounts/9"}, {"GET", "accounts/0"}, {"GET", "accounts/01"}, {"GET", "jobs/123"},
		{"GET", "jobs/12345678-abcd-4321-abcd-123456789abc/input"}, {"POST", "jobs/12345678-abcd-4321-abcd-123456789abc/result"},
		{"GET", "divisions/1002/ratings"}, {"DELETE", "jobs/12345678-abcd-4321-abcd-123456789abc"}, {"GET", "ratings/"},
	} {
		if ratingsRoute(route.method, route.path) != "" {
			t.Fatalf("private/malformed route allowed: %+v", route)
		}
	}
}

func TestRatingTransportAndContextFence(t *testing.T) {
	division := 1001
	permission := true
	calls := 0
	lastPath, lastQuery, lastKey := "", "", ""
	const job = "12345678-abcd-4321-abcd-123456789abc"
	owner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/v1/auth/") {
			if r.URL.Path == "/v1/auth/context" {
				division = 1002
			}
			var selected any = division
			if division == 0 {
				selected = nil
			}
			identity := map[string]any{"user": map[string]any{"role": "staff_admin", "account_id": 9, "organization_id": 1001, "division_id": selected}, "organizations": []any{}}
			if r.URL.Path == "/v1/auth/login" || r.URL.Path == "/v1/auth/context" {
				identity["access_token"], identity["refresh_token"], identity["expires_in"] = "owner-access", "owner-refresh", 900
			}
			json.NewEncoder(w).Encode(identity)
			return
		}
		calls++
		lastPath, lastQuery, lastKey = r.URL.Path, r.URL.RawQuery, r.Header.Get("Idempotency-Key")
		if r.Header.Get("Authorization") != "Bearer owner-access" || r.Header.Get("X-Service-Key") != "" || r.Header.Get("X-Request-ID") == "" {
			t.Error("wrong owner boundary authorization")
		}
		if !strings.HasPrefix(lastPath, "/v1/ratings/divisions/") {
			t.Error("unscoped owner call", lastPath)
		}
		if !permission {
			w.WriteHeader(403)
			w.Write([]byte(`{"status":false,"error":"access_denied"}`))
			return
		}
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/jobs") {
			w.WriteHeader(202)
			json.NewEncoder(w).Encode(map[string]any{"status": true, "data": map[string]any{"job": map[string]any{"id": job, "status": "preparing"}, "status_url": "/v1/ratings/divisions/1001/jobs/" + job}})
			return
		}
		w.Write([]byte(`{"status":true,"data":{"ratings":[],"total":0,"freshness":{"is_stale":true,"reason":"never_calculated"}}}`))
	}))
	defer owner.Close()
	s := New(Config{Auth: owner.URL, Ratings: owner.URL, Origin: "http://127.0.0.1:3001"})
	revision := ""
	var cookie *http.Cookie
	request := func(method, path, key string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", s.config.Origin)
		r.Header.Set("X-CPM-Request", "1")
		r.Header.Set("X-CPM-Context", revision)
		r.Header.Set("Idempotency-Key", key)
		r.Header.Set("X-Service-Key", "never-forward-this")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	w := request("POST", "/bff/auth/login", "")
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	cookie = w.Result().Cookies()[0]
	getRevision := func(raw []byte) string {
		var data struct {
			Revision string `json:"context_revision"`
		}
		json.Unmarshal(raw, &data)
		return data.Revision
	}
	revision = getRevision(w.Body.Bytes())
	w = request("POST", "/bff/ratings/jobs", "same-immutable-key")
	if w.Code != 202 || lastPath != "/v1/ratings/divisions/1001/jobs" || lastKey != "same-immutable-key" || calls != 1 {
		t.Fatal("job request was altered or retried", w.Code, lastPath, lastKey, calls)
	}
	if !strings.Contains(w.Body.String(), "/bff/ratings/jobs/"+job) || strings.Contains(w.Body.String(), "/v1/ratings/") {
		t.Fatal("owner status URL leaked", w.Body.String())
	}
	w = request("GET", "/bff/ratings/ratings?version="+job+"&q=Student&limit=20&offset=1", "")
	if w.Code != 200 || !strings.Contains(lastQuery, "version="+job) || !strings.Contains(lastQuery, "offset=1") {
		t.Fatal("published version/filter query lost", w.Code, lastQuery)
	}
	before := calls
	for _, path := range []string{"ratings?division_id=1002", "ratings?division_ids=1002", "ratings?organization_id=2", "ratings?target_division_id=2", "ratings?url=http://evil.example", "ratings?version=a&version=b", "jobs?version=" + job, "versions?limit=1",
		"report?view=", "report?view=other", "report?view=compact&view=compact", "report?view=compact&offset=1", "table?view=compact", "freshness?view=compact"} {
		if got := request("GET", "/bff/ratings/"+path, "").Code; got != 400 {
			t.Fatalf("invalid query accepted %s: %d", path, got)
		}
	}
	if calls != before {
		t.Fatal("invalid query reached owner")
	}
	old := revision
	w = request("POST", "/bff/auth/context", "")
	revision = getRevision(w.Body.Bytes())
	if w.Code != 200 || revision == old {
		t.Fatal("context change failed")
	}
	w = request("GET", "/bff/ratings/ratings", "")
	if w.Code != 200 || lastPath != "/v1/ratings/divisions/1002/ratings" {
		t.Fatal("new selected cabinet not injected", w.Code, lastPath)
	}
	newRevision := revision
	revision = old
	before = calls
	if request("POST", "/bff/ratings/jobs", "old-cabinet-key").Code != 409 || calls != before {
		t.Fatal("stale mutation reached owner")
	}
	revision = newRevision
	permission = false
	if request("GET", "/bff/ratings/ratings", "").Code != 403 {
		t.Fatal("owner live permission rejection ignored")
	}
	division = 0
	// A missing selected division cannot be replaced by a browser path/query.
	before = calls
	if request("GET", "/bff/ratings/ratings?division_id=1001", "").Code != 400 || calls != before {
		t.Fatal("browser supplied division was accepted")
	}
	if request("GET", "/bff/ratings/ratings", "").Code != 409 || calls != before {
		t.Fatal("missing selected division reached owner")
	}
}

func TestRatingStatusLinksPreserveOtherData(t *testing.T) {
	raw := []byte(`{"status":true,"data":{"job":{"id":"12345678-abcd-4321-abcd-123456789abc"},"status_url":"/v1/ratings/divisions/1001/jobs/12345678-abcd-4321-abcd-123456789abc"}}`)
	if !regexp.MustCompile(`"status_url":"/bff/ratings/jobs/`).Match(ratingsBrowserLinks(raw)) {
		t.Fatal("status link was not adapted")
	}
	for _, raw := range []string{`{"status":true,"data":{"ratings":[]}}`, `{"status":true,"data":{"status_url":"http://evil.example"}}`} {
		if string(ratingsBrowserLinks([]byte(raw))) != raw {
			t.Fatal("unrelated data modified")
		}
	}
}

func TestProgressiveRatingRoutesKeepQueriesAndScopeClosed(t *testing.T) {
	for _, tail := range []string{"table", "freshness", "report"} {
		if ratingsRoute("GET", tail) != "/v1/ratings/divisions/%d/"+tail || ratingsRoute("POST", tail) != "" {
			t.Fatal("read-only summary route mismatch")
		}
		if ratingsQuery("GET", tail, url.Values{"organization_id": {"11"}}) || ratingsQuery("GET", tail, url.Values{"division_id": {"17"}}) || ratingsQuery("GET", tail, url.Values{"version": {"a", "b"}}) {
			t.Fatal("summary query expanded scope")
		}
	}
	if !ratingsQuery("GET", "table", url.Values{"q": {"Ирина"}, "limit": {"50"}, "offset": {"50"}, "version": {"12345678-abcd-4321-abcd-123456789abc"}}) || ratingsQuery("GET", "freshness", url.Values{"q": {"x"}}) {
		t.Fatal("table/freshness query contract mismatch")
	}
}

func TestRatingsReportEncoding(t *testing.T) {
	for _, tc := range []struct {
		encoding string
		want     bool
	}{
		{"", false}, {"identity", false}, {"br, zstd", false},
		{"gzip, deflate, br", true}, {"GZip; Q=0.8", true}, {"*", true},
		{"gzip;q=0, *", false}, {"*, gzip;q=0.000", false}, {"gzip;q=invalid", false},
		{"gzip;q=0.2, identity;q=0.9", false}, {"*;q=0, gzip", true},
	} {
		if got := acceptsReportGzip([]string{tc.encoding}); got != tc.want {
			t.Errorf("Accept-Encoding %q: got gzip=%t", tc.encoding, got)
		}
	}
	if acceptsReportGzip([]string{"*", "gzip;q=0"}) {
		t.Error("ignored explicit opt-out on second header")
	}
}

func TestRatingsReportTransport(t *testing.T) {
	const version = "12345678-abcd-4321-abcd-123456789abc"
	const deniedVersion = "12345678-abcd-4321-abcd-123456789ab1"
	const malformedVersion = "12345678-abcd-4321-abcd-123456789ab2"
	payload := `{"status":true,"data":{"students":[` + strings.Repeat(`{"name":"Ученик"},`, 500) + `{}]}}`
	owner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/auth/me":
			io.WriteString(w, `{"user":{"division_id":1001,"organization_id":1001,"role":"staff_admin"}}`)
			return
		case "/v1/ratings/divisions/1001/report":
			switch r.URL.RawQuery {
			case "", "version=" + version + "&view=compact":
			case "view=compact":
				io.WriteString(w, `{"status":true,"data":{"students":[]}}`)
				return
			case "version=" + deniedVersion + "&view=compact":
				w.WriteHeader(403)
				io.WriteString(w, `{"error":"access_denied","private":true}`)
				return
			case "version=" + malformedVersion + "&view=compact":
				io.WriteString(w, payload[:len(payload)-1])
				return
			default:
				t.Errorf("unexpected query %s", r.URL.RawQuery)
			}
		case "/v1/ratings/divisions/1001/table":
		default:
			t.Errorf("unexpected owner path %s", r.URL.Path)
		}
		io.WriteString(w, payload)
	}))
	defer owner.Close()
	s := New(Config{Auth: owner.URL, Ratings: owner.URL, Origin: "http://127.0.0.1:3001"})
	defer s.Close()
	id, v := random(), testSession()
	if err := s.store.Create(t.Context(), id, v); err != nil {
		t.Fatal(err)
	}
	request := func(tail, encoding string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/bff/ratings/"+tail, nil)
		r.Header.Set("Origin", s.config.Origin)
		r.Header.Set("X-CPM-Request", "1")
		r.Header.Set("X-CPM-Context", v.revision)
		r.Header.Set("Accept-Encoding", encoding)
		r.AddCookie(&http.Cookie{Name: "cpm_bff", Value: id})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	for _, tail := range []string{"report", "report?view=compact&version=" + version} {
		w := request(tail, "gzip, br")
		vary := w.Header().Values("Vary")
		if w.Code != 200 || w.Header().Get("Content-Encoding") != "gzip" || w.Header().Get("Cache-Control") != "no-store" ||
			!slices.Contains(vary, "Origin") || !slices.Contains(vary, "Accept-Encoding") || w.Body.Len() >= len(payload) {
			t.Fatalf("%s: unexpected response %d, %v, %d bytes", tail, w.Code, w.Header(), w.Body.Len())
		}
		gz, err := gzip.NewReader(w.Body)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(gz)
		gz.Close()
		if err != nil || string(got) != payload {
			t.Fatalf("report round trip failed: %v", err)
		}
		w = request(tail, "br, gzip;q=0")
		if w.Code != 200 || w.Header().Get("Content-Encoding") != "" || w.Body.String() != payload || !slices.Contains(w.Header().Values("Vary"), "Accept-Encoding") {
			t.Fatal("identity report changed")
		}
	}
	for tail, code := range map[string]int{
		"report?view=compact": 200, "table": 200, "report?version=" + deniedVersion + "&view=compact": 403,
		"report?version=" + malformedVersion + "&view=compact": 502,
	} {
		w := request(tail, "gzip")
		if w.Code != code || w.Header().Get("Content-Encoding") != "" || strings.Contains(w.Body.String(), "private") {
			t.Fatalf("unexpected response for %s: %d, %v", tail, w.Code, w.Header())
		}
	}
}
