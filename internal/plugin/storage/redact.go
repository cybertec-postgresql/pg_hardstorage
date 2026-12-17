package storage

import (
	"net/url"
	"strings"
)

// redactedValue replaces every secret RedactURL finds.
const redactedValue = "****"

// secretParamFragments mark a repository URL query parameter as a
// credential when its lower-cased name contains one of them:
// azblob's account_key, an Azure SAS (sig=), S3 presigned
// X-Amz-Signature / X-Amz-Security-Token, and the generic
// token= / secret= / password= forms. No non-secret backend
// parameter (endpoint, region, profile, credentials_env,
// credentials_file, storage_class, ...) contains any of them.
var secretParamFragments = []string{"key", "secret", "token", "sig", "sas", "pass", "pwd"}

func isSecretParam(name string) bool {
	name = strings.ToLower(name)
	for _, frag := range secretParamFragments {
		if strings.Contains(name, frag) {
			return true
		}
	}
	return false
}

// RedactURL returns a repository URL fit for terminal output, logs,
// JSON results and error messages: the value of every secret query
// parameter and any userinfo password become "****"; everything else
// is kept byte for byte, so a URL without secrets comes back unchanged
// and suggested commands built from it still paste.
//
// The config file and the storage plugins need the real URL; this is
// for display only. The rewrite is string-based rather than
// url.Parse/String: a repo URL may not parse (a Windows file:// path)
// and a failed parse must not become a reason to print the secret.
func RedactURL(raw string) string {
	body, frag, hasFrag := strings.Cut(raw, "#")
	base, query, hasQuery := strings.Cut(body, "?")
	base = redactUserinfoPassword(base)
	if hasQuery {
		parts := strings.Split(query, "&")
		for i, kv := range parts {
			k, _, hasEq := strings.Cut(kv, "=")
			name, err := url.QueryUnescape(k)
			if err != nil {
				name = k
			}
			if hasEq && isSecretParam(name) {
				parts[i] = k + "=" + redactedValue
			}
		}
		base += "?" + strings.Join(parts, "&")
	}
	if hasFrag {
		base += "#" + frag
	}
	return base
}

// redactUserinfoPassword masks the password in scheme://user:password@host/...
func redactUserinfoPassword(s string) string {
	i := strings.Index(s, "://")
	if i < 0 {
		return s
	}
	authStart := i + 3
	authEnd := len(s)
	if j := strings.IndexByte(s[authStart:], '/'); j >= 0 {
		authEnd = authStart + j
	}
	auth := s[authStart:authEnd]
	at := strings.LastIndexByte(auth, '@')
	if at < 0 {
		return s
	}
	user, _, hasPass := strings.Cut(auth[:at], ":")
	if !hasPass {
		return s
	}
	return s[:authStart] + user + ":" + redactedValue + auth[at:] + s[authEnd:]
}
