package cli_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/cli"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/output"
)

// The fs backend ignores the query string, which lets these tests
// carry an azblob-style account_key through the real commands without
// a storage emulator.
const redactTestSecret = "Zm9vYmFyc2VjcmV0a2V5"

func runRepoURLCmd(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	root := cli.NewRoot()
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs(args)
	exit := cli.Run(root)
	return exit, stdout.String(), stderr.String()
}

func TestRepoInit_RedactsSecretQueryParams(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			url := "file://" + t.TempDir() + "?account_key=" + redactTestSecret
			exit, stdout, stderr := runRepoURLCmd(t, "repo", "init", url, "-o", format)
			if exit != int(output.ExitOK) {
				t.Fatalf("exit = %d; stderr=%s", exit, stderr)
			}
			if strings.Contains(stdout+stderr, redactTestSecret) {
				t.Fatalf("account_key printed in clear text:\n%s%s", stdout, stderr)
			}
			if !strings.Contains(stdout, "account_key=****") {
				t.Errorf("redacted URL missing from output:\n%s", stdout)
			}
		})
	}
}

func TestRepoInit_AlreadyExists_RedactsSecret(t *testing.T) {
	url := "file://" + t.TempDir() + "?account_key=" + redactTestSecret
	if exit, _, stderr := runRepoURLCmd(t, "repo", "init", url); exit != int(output.ExitOK) {
		t.Fatalf("first init exit = %d; stderr=%s", exit, stderr)
	}
	exit, stdout, stderr := runRepoURLCmd(t, "repo", "init", url, "-o", "json")
	if exit != int(output.ExitConflict) {
		t.Fatalf("exit = %d, want ExitConflict", exit)
	}
	if strings.Contains(stdout+stderr, redactTestSecret) {
		t.Fatalf("conflict error printed the account_key:\n%s", stderr)
	}
}

// openRepo's notfound.repo message is shared by repo check and most
// read commands.
func TestRepoCheck_NotFound_RedactsSecret(t *testing.T) {
	url := "file://" + t.TempDir() + "?account_key=" + redactTestSecret
	exit, stdout, stderr := runRepoURLCmd(t, "repo", "check", url, "-o", "json")
	if exit == int(output.ExitOK) {
		t.Fatalf("repo check on an empty directory succeeded")
	}
	if !strings.Contains(stderr, "notfound.repo") {
		t.Fatalf("expected notfound.repo, got:\n%s", stderr)
	}
	if strings.Contains(stdout+stderr, redactTestSecret) {
		t.Fatalf("notfound.repo error printed the account_key:\n%s", stderr)
	}
}

func TestRepoCheck_HeaderRedactsSecret(t *testing.T) {
	w := newReadWorld(t)
	url := w.repoURL + "?account_key=" + redactTestSecret
	stdout, stderr, exit := runCLI(t, "repo", "check", url, "-o", "text")
	if exit != int(output.ExitOK) {
		t.Fatalf("exit = %d; stderr=%s", exit, stderr)
	}
	if strings.Contains(stdout+stderr, redactTestSecret) {
		t.Fatalf("repo check printed the account_key:\n%s", stdout)
	}
	if !strings.Contains(stdout, "repo check — "+w.repoURL+"?account_key=****") {
		t.Errorf("header missing the redacted URL:\n%s", stdout)
	}
}

// A URL without secrets must come back unchanged, so suggested
// commands and scripts that read the url field keep working.
func TestRepoInit_URLWithoutSecretUnchanged(t *testing.T) {
	url := "file://" + t.TempDir()
	exit, stdout, stderr := runRepoURLCmd(t, "repo", "init", url, "-o", "text")
	if exit != int(output.ExitOK) {
		t.Fatalf("exit = %d; stderr=%s", exit, stderr)
	}
	if !strings.Contains(stdout, "URL:    "+url+"\n") {
		t.Errorf("URL line changed:\n%s", stdout)
	}
}
