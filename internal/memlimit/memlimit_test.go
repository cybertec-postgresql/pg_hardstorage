package memlimit

import (
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func run(t *testing.T, root string, env map[string]string) (Result, int64) {
	t.Helper()
	var got int64 = -1
	f := fs{
		root: root,
		getenv: func(k string) (string, bool) {
			v, ok := env[k]
			return v, ok
		},
		setLimit: func(v int64) int64 { got = v; return 0 },
	}
	return f.apply(), got
}

func TestApply(t *testing.T) {
	const mib = 1 << 20
	tests := []struct {
		name    string
		files   map[string]string
		env     map[string]string
		want    int64 // soft limit set, -1 = not called
		wantWhy string
	}{
		{
			name: "v2 container namespace root",
			files: map[string]string{
				"proc/self/cgroup":         "0::/\n",
				"sys/fs/cgroup/memory.max": "134217728\n",
			},
			want: 96 * mib, wantWhy: "applied",
		},
		{
			name: "v2 systemd unit, limit on parent slice",
			files: map[string]string{
				"proc/self/cgroup": "0::/system.slice/pg.service\n",
				"sys/fs/cgroup/system.slice/pg.service/memory.max": "max\n",
				"sys/fs/cgroup/system.slice/memory.max":            "1073741824\n",
				"sys/fs/cgroup/memory.max":                         "max\n",
			},
			want: 768 * mib, wantWhy: "applied",
		},
		{
			name: "v2 tightest of the path wins",
			files: map[string]string{
				"proc/self/cgroup":             "0::/a/b\n",
				"sys/fs/cgroup/a/b/memory.max": "268435456\n",
				"sys/fs/cgroup/a/memory.max":   "134217728\n",
			},
			want: 96 * mib, wantWhy: "applied",
		},
		{
			name: "v2 no limit",
			files: map[string]string{
				"proc/self/cgroup":         "0::/user.slice\n",
				"sys/fs/cgroup/memory.max": "max\n",
			},
			want: -1, wantWhy: "no-limit",
		},
		{
			name: "v1 limit",
			files: map[string]string{
				"proc/self/cgroup": "12:cpu,cpuacct:/\n4:memory:/docker/abc\n",
				"sys/fs/cgroup/memory/docker/abc/memory.limit_in_bytes": "268435456\n",
				"sys/fs/cgroup/memory/memory.limit_in_bytes":            "9223372036854771712\n",
			},
			want: 192 * mib, wantWhy: "applied",
		},
		{
			name: "v1 unlimited sentinel",
			files: map[string]string{
				"proc/self/cgroup":                           "4:memory:/\n",
				"sys/fs/cgroup/memory/memory.limit_in_bytes": "9223372036854771712\n",
			},
			want: -1, wantWhy: "no-limit",
		},
		{
			name: "explicit GOMEMLIMIT wins",
			files: map[string]string{
				"proc/self/cgroup":         "0::/\n",
				"sys/fs/cgroup/memory.max": "134217728\n",
			},
			env:  map[string]string{"GOMEMLIMIT": "off"},
			want: -1, wantWhy: "env",
		},
		{
			name:  "nothing readable",
			files: map[string]string{},
			want:  -1, wantWhy: "no-limit",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for rel, c := range tc.files {
				write(t, root, rel, c)
			}
			res, got := run(t, root, tc.env)
			if got != tc.want {
				t.Errorf("soft limit = %d, want %d", got, tc.want)
			}
			if res.Reason != tc.wantWhy {
				t.Errorf("reason = %q, want %q", res.Reason, tc.wantWhy)
			}
		})
	}
}
