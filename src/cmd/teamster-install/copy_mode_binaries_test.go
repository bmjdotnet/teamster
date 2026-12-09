package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestCopyModeBinaries(t *testing.T) {
	cases := []struct {
		name        string
		staged      map[string]string // files in builddir
		installed   map[string]string // files in basedir/bin
		names       []string
		wantInstall map[string]string // expected basedir/bin content afterwards
		wantOut     string            // substring of stdout, "" = stdout must be empty
		wantErr     string            // substring of stderr, "" = stderr must be empty
	}{
		{
			name:        "prometheus not staged, existing kept and announced",
			installed:   map[string]string{"prometheus": "newer"},
			names:       []string{"prometheus"},
			wantInstall: map[string]string{"prometheus": "newer"},
			wantOut:     "keeping existing",
		},
		{
			name:    "otelcol not staged and not installed warns on stderr",
			names:   []string{"otelcol-contrib"},
			wantErr: "no binary will be present",
		},
		{
			name:        "staged binary overwrites the installed one",
			staged:      map[string]string{"prometheus": "pinned"},
			installed:   map[string]string{"prometheus": "old"},
			names:       []string{"prometheus"},
			wantInstall: map[string]string{"prometheus": "pinned"},
		},
		{
			name:        "grafana-server never staged at the pinned Grafana: silent, no false alarm (fresh install)",
			names:       []string{"grafana", "grafana-server"},
			staged:      map[string]string{"grafana": "g"},
			wantInstall: map[string]string{"grafana": "g"},
		},
		{
			name:        "grafana-server not staged but present from an older Grafana: still silent",
			staged:      map[string]string{"grafana": "g"},
			installed:   map[string]string{"grafana-server": "old"},
			names:       []string{"grafana", "grafana-server"},
			wantInstall: map[string]string{"grafana": "g", "grafana-server": "old"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			build, base := t.TempDir(), t.TempDir()
			for n, c := range tc.staged {
				writeFile(t, filepath.Join(build, n), c)
			}
			for n, c := range tc.installed {
				writeFile(t, filepath.Join(base, "bin", n), c)
			}
			var out, errOut bytes.Buffer
			if err := copyModeBinaries(build, base, tc.names, &out, &errOut); err != nil {
				t.Fatal(err)
			}
			for n, want := range tc.wantInstall {
				got, err := os.ReadFile(filepath.Join(base, "bin", n))
				if err != nil || string(got) != want {
					t.Errorf("bin/%s = %q (err %v), want %q", n, got, err, want)
				}
			}
			check := func(stream string, got *bytes.Buffer, want string) {
				if want == "" && got.Len() != 0 {
					t.Errorf("%s should be empty, got %q", stream, got.String())
				}
				if want != "" && !strings.Contains(got.String(), want) {
					t.Errorf("%s = %q, want substring %q", stream, got.String(), want)
				}
			}
			check("stdout", &out, tc.wantOut)
			check("stderr", &errOut, tc.wantErr)
		})
	}
}
