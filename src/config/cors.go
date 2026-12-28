package config

import (
	"net"
	"net/url"
	"os"
	"strings"

	"github.com/spf13/viper"
)

const (
	AdminCORSOriginsConfigKey = "admin_cors_origins"
	AdminCORSOriginsEnvKey    = "ADMIN_CORS_ORIGINS"
)

// AdminCORSAllowedOrigins returns the deduplicated list of exact origins
// allowed to call /admin/api/v1/* cross-origin.
//
// The whitelist starts from the origin of app_uri (if configured, ignoring any
// path suffix) and appends comma-separated origins from ADMIN_CORS_ORIGINS
// (if set and non-empty) or the viper key admin_cors_origins. Wildcards and
// malformed origins are ignored.
func AdminCORSAllowedOrigins() []string {
	origins := make([]string, 0, 4)
	seen := make(map[string]struct{}, 4)
	add := func(raw string, allowPath bool) {
		origin, ok := normalizeCORSOrigin(raw, allowPath)
		if !ok {
			return
		}
		if _, exists := seen[origin]; exists {
			return
		}
		seen[origin] = struct{}{}
		origins = append(origins, origin)
	}

	add(GetAppUri(), true)

	extra := strings.TrimSpace(os.Getenv(AdminCORSOriginsEnvKey))
	if extra == "" {
		extra = strings.TrimSpace(viper.GetString(AdminCORSOriginsConfigKey))
	}
	if extra != "" {
		for _, item := range strings.Split(extra, ",") {
			add(item, false)
		}
	}
	return origins
}

// IsAdminCORSOriginAllowed reports whether the incoming HTTP Origin header
// matches an entry in the configured admin CORS whitelist.
func IsAdminCORSOriginAllowed(origin string) bool {
	normalized, ok := normalizeRequestCORSOrigin(origin)
	if !ok {
		return false
	}
	for _, allowed := range AdminCORSAllowedOrigins() {
		if normalized == allowed {
			return true
		}
	}
	return false
}

func normalizeRequestCORSOrigin(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.Contains(raw, "*") {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	if u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.User != nil {
		return "", false
	}
	return canonicalOriginFromURL(u)
}

func normalizeCORSOrigin(raw string, allowPath bool) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.Contains(raw, "*") {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", false
	}
	if !allowPath && u.Path != "" && u.Path != "/" {
		return "", false
	}
	return canonicalOriginFromURL(u)
}

func canonicalOriginFromURL(u *url.URL) (string, bool) {
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	if strings.HasSuffix(u.Host, ":") {
		return "", false
	}
	hostname := strings.ToLower(u.Hostname())
	if hostname == "" || strings.Contains(hostname, "*") {
		return "", false
	}
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	host := hostname
	if port != "" {
		host = net.JoinHostPort(hostname, port)
	} else if strings.Contains(hostname, ":") {
		host = "[" + hostname + "]"
	}
	return scheme + "://" + host, true
}
