package server

import (
	"strconv"
	"strings"
)

// isPeerAllowedByPolicy determines whether a local Unix socket peer is authorized
// to connect on behalf of the fnOS gateway or application service.
func isPeerAllowedByPolicy(uid, selfEUID, pkgUID uint32, hasPkgUID bool, procComm, allowedUIDsEnv, allowedCommsEnv string) bool {
	if uid == 0 || uid == selfEUID {
		return true
	}
	if hasPkgUID && uid == pkgUID {
		return true
	}

	for _, tok := range splitPolicyTokens(allowedUIDsEnv) {
		if parsed, err := strconv.ParseUint(tok, 10, 32); err == nil && uint32(parsed) == uid {
			return true
		}
	}

	if uid >= 1000 {
		return false
	}

	comm := strings.ToLower(strings.TrimSpace(procComm))
	if comm == "" {
		return false
	}

	switch comm {
	case "nginx", "openresty", "caddy", "envoy", "haproxy":
		return true
	}
	if strings.HasPrefix(comm, "trim") || strings.HasPrefix(comm, "fn-gateway") || strings.HasPrefix(comm, "fn_gateway") {
		return true
	}

	for _, pattern := range splitPolicyTokens(allowedCommsEnv) {
		p := strings.ToLower(pattern)
		if strings.HasSuffix(p, "*") {
			if strings.HasPrefix(comm, strings.TrimSuffix(p, "*")) {
				return true
			}
			continue
		}
		if comm == p {
			return true
		}
	}
	return false
}

func splitPolicyTokens(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
}
