// repo_url_redact.go — thin wrapper over storage.RedactURL.
package cli

import "github.com/cybertec-postgresql/pg_hardstorage/internal/plugin/storage"

// redactRepoURL is for what a command shows (text, JSON, error
// messages); anything that opens the repository keeps the real URL.
func redactRepoURL(u string) string { return storage.RedactURL(u) }
