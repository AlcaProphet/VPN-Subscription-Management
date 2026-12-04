package server

import (
	"net/http"
	"path"
	"regexp"
	"strings"

	"vpn-sub/internal/proxytrust"
)

var appPrefixPattern = regexp.MustCompile(`^/[A-Za-z0-9._~/\-]+$`)

func normalizeAppPrefix(value string) (string, bool) {
	prefix := strings.TrimSuffix(value, "/")
	if prefix != "" && (len(prefix) > 1024 || !appPrefixPattern.MatchString(prefix) || path.Clean(prefix) != prefix) {
		return "", false
	}
	return prefix, true
}

// forwardedAppPrefix 只使用可信代理提供的单一应用路径前缀。
func forwardedAppPrefix(r *http.Request, trust *proxytrust.Policy) (string, bool) {
	if trust == nil || !trust.Trusted(r.RemoteAddr) {
		return "", true
	}
	values := r.Header.Values("X-Forwarded-Prefix")
	switch len(values) {
	case 0:
		return "", true
	case 1:
		return normalizeAppPrefix(values[0])
	default:
		return "", false
	}
}
