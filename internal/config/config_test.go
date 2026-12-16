package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func load(t *testing.T, body string) (Config, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return Load(p)
}

func TestExampleConfigsLoad(t *testing.T) {
	for _, p := range []string{"../../deploy-agent.example.json", "../../examples/trckflo.json"} {
		if _, err := Load(p); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
	}
}

func TestExeConfig(t *testing.T) {
	abs := filepath.Join(t.TempDir(), "TRCKFLO")
	absJSON := strings.ReplaceAll(abs, `\`, `\\`)
	base := `{"app":"trckflo","desired":{"source":"file","path":"d.txt"},
	 "verify":{"url":"http://127.0.0.1:8093/healthz"},
	 "runtime":{"type":"exe","install_dir":"` + absJSON + `",%s}}`

	cfg, err := load(t, strings.Replace(base, "%s", `"github_repo":"plantops/trckflo","asset_name":"t-{tag}.zip","service":"trckflo"`, 1))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Runtime.CacheDir != filepath.Join(abs, ".deploy-agent") || cfg.BaseDir() != abs {
		t.Fatalf("defaults: cache=%s base=%s", cfg.Runtime.CacheDir, cfg.BaseDir())
	}

	bad := map[string]string{
		"no source":       `"service":"trckflo"`,
		"two sources":     `"github_repo":"a/b","asset_name":"x.zip","asset_url":"https://x/{tag}","service":"s"`,
		"no asset name":   `"github_repo":"a/b","service":"s"`,
		"http url":        `"asset_url":"http://x/{tag}.zip","service":"s"`,
		"no control":      `"github_repo":"a/b","asset_name":"x.zip"`,
		"half control":    `"github_repo":"a/b","asset_name":"x.zip","stop_command":["x"]`,
		"service quote":   `"github_repo":"a/b","asset_name":"x.zip","service":"a'b"`,
		"exe_name path":   `"github_repo":"a/b","asset_name":"x.exe","exe_name":"../x.exe","service":"s"`,
		"bad repo format": `"github_repo":"trckflo","asset_name":"x.zip","service":"s"`,
	}
	for name, rt := range bad {
		if _, err := load(t, strings.Replace(base, "%s", rt, 1)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestComposeStillNeedsImage(t *testing.T) {
	_, err := load(t, `{"app":"a","desired":{"source":"file","path":"d"},"verify":{"url":"http://x/healthz"},
	 "runtime":{"compose_dir":"/opt/a","service":"app"}}`)
	if err == nil || !strings.Contains(err.Error(), "image is required") {
		t.Fatalf("want image error, got %v", err)
	}
}
