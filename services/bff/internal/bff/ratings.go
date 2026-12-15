package bff

import (
	"compress/gzip"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Public operations only. The selected cabinet is injected from live auth;
// immutable calculation inputs and service-key callbacks never cross the BFF.
const ratingUUID = `[a-fA-F0-9]{8}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{12}`

var ratingRoutes = regexp.MustCompile(`^(GET (jobs|jobs/` + ratingUUID + `|ratings|table|freshness|me|accounts/[1-9][0-9]{0,18}|versions|report)|POST (jobs|jobs/` + ratingUUID + `/(cancel|retry)))$`)
var ratingStatusURL = regexp.MustCompile(`^/v1/ratings/divisions/[1-9][0-9]*/jobs/(` + ratingUUID + `)$`)

func ratingsRoute(method, tail string) string {
	if !ratingRoutes.MatchString(method + " " + tail) {
		return ""
	}
	return "/v1/ratings/divisions/%d/" + tail
}

func ratingsQuery(method, tail string, query url.Values) bool {
	allowed := map[string]bool{}
	if method == "GET" {
		switch {
		case tail == "jobs":
			allowed["limit"], allowed["offset"] = true, true
		case tail == "ratings" || tail == "table":
			allowed["q"], allowed["limit"], allowed["offset"], allowed["version"] = true, true, true, true
		case tail == "report":
			allowed["version"] = true
			allowed["view"] = query.Get("view") == "compact"
		case tail == "me" || tail == "freshness" || strings.HasPrefix(tail, "accounts/"):
			allowed["version"] = true
		}
	}
	for key, values := range query {
		if !allowed[key] || len(values) != 1 {
			return false
		}
	}
	return true
}

func ratingsBrowserLinks(raw []byte) []byte {
	var env map[string]json.RawMessage
	if json.Unmarshal(raw, &env) != nil {
		return raw
	}
	var data map[string]json.RawMessage
	if json.Unmarshal(env["data"], &data) != nil {
		return raw
	}
	var link string
	if json.Unmarshal(data["status_url"], &link) != nil {
		return raw
	}
	match := ratingStatusURL.FindStringSubmatch(link)
	if len(match) == 0 {
		return raw
	}
	data["status_url"], _ = json.Marshal("/bff/ratings/jobs/" + match[1])
	env["data"], _ = json.Marshal(data)
	result, err := json.Marshal(env)
	if err != nil {
		return raw
	}
	return result
}

// Reports contain no job links. Write the validated JSON directly, optionally
// compressing it on the wire without buffering another copy of the payload.
func writeRatingsReport(w http.ResponseWriter, r *http.Request, data []byte) {
	w.Header().Add("Vary", "Accept-Encoding")
	if len(data) < 1024 || !acceptsReportGzip(r.Header.Values("Accept-Encoding")) {
		upstream(w, http.StatusOK, data)
		return
	}
	gz, err := gzip.NewWriterLevel(w, gzip.BestSpeed)
	if err != nil {
		upstream(w, http.StatusOK, data)
		return
	}
	w.Header().Set("Content-Encoding", "gzip")
	w.WriteHeader(http.StatusOK)
	_, _ = gz.Write(data)
	_ = gz.Close()
}

func acceptsReportGzip(values []string) bool {
	// A specific coding overrides the wildcard, even when q=0.
	var wildcard, identity float64
	gzipQuality := -1.0
	for _, line := range values {
		for item := range strings.SplitSeq(line, ",") {
			name, param, weighted := strings.Cut(item, ";")
			q := 1.0
			if weighted {
				key, value, ok := strings.Cut(param, "=")
				weight, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				if !ok || !strings.EqualFold(strings.TrimSpace(key), "q") || err != nil || !(weight >= 0 && weight <= 1) {
					weight = 0
				}
				q = weight
			}
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "gzip", "x-gzip":
				gzipQuality = q
			case "*":
				wildcard = q
			case "identity":
				identity = q
			}
		}
	}
	if gzipQuality < 0 {
		gzipQuality = wildcard
	}
	return gzipQuality > 0 && gzipQuality >= identity
}
