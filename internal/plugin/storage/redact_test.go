package storage_test

import (
	"strings"
	"testing"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/plugin/storage"
)

func TestRedactURL(t *testing.T) {
	const key = "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq%2FK1SZFPTOtr%2FKBHBeksoGMGw%3D%3D"
	cases := []struct {
		name, in, want string
	}{
		{
			name: "azblob account_key",
			in:   "azblob://acct/c?endpoint=http://127.0.0.1:10000/acct&allow_http=true&account_key=" + key,
			want: "azblob://acct/c?endpoint=http://127.0.0.1:10000/acct&allow_http=true&account_key=****",
		},
		{
			name: "account_key first, other params kept in order",
			in:   "azblob://acct/c?account_key=" + key + "&access_tier=cool",
			want: "azblob://acct/c?account_key=****&access_tier=cool",
		},
		{
			name: "azure SAS signature",
			in:   "azblob://acct/c?sv=2022-11-02&sig=abc%2Bdef&se=2027-01-01",
			want: "azblob://acct/c?sv=2022-11-02&sig=****&se=2027-01-01",
		},
		{
			name: "s3 presigned and session token, mixed case",
			in:   "s3://b/p?region=eu-central-1&X-Amz-Signature=deadbeef&X-Amz-Security-Token=tok",
			want: "s3://b/p?region=eu-central-1&X-Amz-Signature=****&X-Amz-Security-Token=****",
		},
		{
			name: "percent-encoded parameter name",
			in:   "azblob://acct/c?account%5Fkey=" + key,
			want: "azblob://acct/c?account%5Fkey=****",
		},
		{
			name: "userinfo password",
			in:   "sftp://backup:hunter2@host:22/srv/repo",
			want: "sftp://backup:****@host:22/srv/repo",
		},
		{
			name: "userinfo without password untouched",
			in:   "sftp://backup@host/srv/repo",
			want: "sftp://backup@host/srv/repo",
		},
		{
			name: "non-secret parameters untouched",
			in:   "s3://b/p?region=us-east-1&profile=prod&credentials_env=AWS_PROD&credentials_file=/etc/gcs.json&path_style=true",
			want: "s3://b/p?region=us-east-1&profile=prod&credentials_env=AWS_PROD&credentials_file=/etc/gcs.json&path_style=true",
		},
		{
			name: "secret key without value left as is",
			in:   "azblob://acct/c?account_key",
			want: "azblob://acct/c?account_key",
		},
		{
			name: "fragment kept",
			in:   "azblob://acct/c?account_key=" + key + "#frag",
			want: "azblob://acct/c?account_key=****#frag",
		},
		{name: "plain file URL", in: "file:///var/lib/pg_hardstorage", want: "file:///var/lib/pg_hardstorage"},
		{name: "windows drive path", in: `file://C:\repo`, want: `file://C:\repo`},
		{name: "empty", in: "", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := storage.RedactURL(tc.in)
			if got != tc.want {
				t.Fatalf("RedactURL(%q)\n got  %q\n want %q", tc.in, got, tc.want)
			}
			if strings.Contains(got, key) {
				t.Fatalf("RedactURL leaked the key: %q", got)
			}
		})
	}
}

// A URL that does not parse must still lose its secret: the rewrite
// never falls back to echoing the input.
func TestRedactURLUnparseable(t *testing.T) {
	in := "azblob://acct/c?endpoint=%zz&account_key=s3cr3t"
	got := storage.RedactURL(in)
	if strings.Contains(got, "s3cr3t") {
		t.Fatalf("RedactURL(%q) = %q, secret survived", in, got)
	}
}
