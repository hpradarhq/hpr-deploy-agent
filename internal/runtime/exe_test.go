package runtime

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ngtrthanh/deploy-agent/internal/desired"
)

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// fakeGitHub serves releases like the GitHub API: /repos/o/r/releases/tags/<tag>
// lists assets whose url points at /assets/<tag>/<name>.
type fakeGitHub struct {
	assets map[string][]byte // "<tag>/<name>" -> body
	hits   atomic.Int32
	srv    *httptest.Server
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	f := &fakeGitHub{assets: map[string][]byte{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer secret-token" {
			http.Error(w, "no auth", http.StatusNotFound)
			return
		}
		if tag, ok := strings.CutPrefix(r.URL.Path, "/repos/plantops/trckflo/releases/tags/"); ok {
			type asset struct {
				Name string `json:"name"`
				URL  string `json:"url"`
			}
			var out struct {
				Assets []asset `json:"assets"`
			}
			for key := range f.assets {
				if t, name, _ := strings.Cut(key, "/"); t == tag {
					out.Assets = append(out.Assets, asset{name, f.srv.URL + "/repos/plantops/trckflo/releases/assets/" + key})
				}
			}
			if len(out.Assets) == 0 {
				http.NotFound(w, r)
				return
			}
			json.NewEncoder(w).Encode(out)
			return
		}
		if key, ok := strings.CutPrefix(r.URL.Path, "/repos/plantops/trckflo/releases/assets/"); ok {
			if r.Header.Get("Accept") != "application/octet-stream" {
				http.Error(w, "want octet-stream", http.StatusBadRequest)
				return
			}
			if b, ok := f.assets[key]; ok {
				w.Write(b)
				return
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGitHub) publish(tag string, files map[string]string) {
	name := "trckflo-" + tag + "-windows-x64.zip"
	z := zipOf(files)
	f.assets[tag+"/"+name] = z
	f.assets[tag+"/"+name+".sha256"] = []byte(strings.ToUpper(sum(z)) + "  " + name + "\n")
}

func zipOf(files map[string]string) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, _ := zw.Create(name)
		w.Write([]byte(body))
	}
	zw.Close()
	return buf.Bytes()
}

type recorder struct{ calls []string }

func (r *recorder) run(_ context.Context, argv []string) error {
	r.calls = append(r.calls, argv[len(argv)-1])
	return nil
}

func newExe(t *testing.T, gh *fakeGitHub, rec *recorder) *Exe {
	dir := t.TempDir()
	return &Exe{
		InstallDir:   filepath.Join(dir, "TRCKFLO"),
		CacheDir:     filepath.Join(dir, "cache"),
		GitHubRepo:   "plantops/trckflo",
		AssetName:    "trckflo-{tag}-windows-x64.zip",
		GitHubAPI:    gh.srv.URL,
		Token:        "secret-token",
		StopCommand:  []string{"stop"},
		StartCommand: []string{"start"},
		Run:          rec.run,
	}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

var (
	v1 = desired.Release{GitSHA: strings.Repeat("1", 40), ImageTag: "v0.7.1"}
	v2 = desired.Release{GitSHA: strings.Repeat("2", 40), ImageTag: "v0.7.2"}
)

func TestExeInstallUpgradeAndRollback(t *testing.T) {
	gh := newFakeGitHub(t)
	gh.publish("v0.7.1", map[string]string{"trckflo.exe": "sup-1", "bin/wr.exe": "wr-1"})
	gh.publish("v0.7.2", map[string]string{"trckflo.exe": "sup-2", "bin/wr.exe": "wr-2"})
	rec := &recorder{}
	r := newExe(t, gh, rec)
	ctx := context.Background()

	// Config and data next to the binaries must survive an update.
	os.MkdirAll(filepath.Join(r.InstallDir, "data"), 0o755)
	os.WriteFile(filepath.Join(r.InstallDir, "config.yaml"), []byte("keep"), 0o644)

	for _, rel := range []desired.Release{v1, v2} {
		if err := r.Pull(ctx, rel); err != nil {
			t.Fatalf("pull %s: %v", rel.ImageTag, err)
		}
		if err := r.Apply(ctx, rel); err != nil {
			t.Fatalf("apply %s: %v", rel.ImageTag, err)
		}
	}
	if got := read(t, filepath.Join(r.InstallDir, "bin", "wr.exe")); got != "wr-2" {
		t.Fatalf("wr.exe = %q, want wr-2", got)
	}
	if got := read(t, filepath.Join(r.CacheDir, "previous", "trckflo.exe")); got != "sup-1" {
		t.Fatalf("backup = %q, want sup-1", got)
	}
	if got := read(t, filepath.Join(r.InstallDir, "config.yaml")); got != "keep" {
		t.Fatalf("config.yaml changed: %q", got)
	}
	if got := strings.Join(rec.calls, ","); got != "stop,start,stop,start" {
		t.Fatalf("service calls = %s", got)
	}

	// Rolling back to a cached release needs no network.
	before := gh.hits.Load()
	if err := r.Pull(ctx, v1); err != nil {
		t.Fatal(err)
	}
	if gh.hits.Load() != before {
		t.Fatal("cached release was downloaded again")
	}
	if err := r.Apply(ctx, v1); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(r.InstallDir, "trckflo.exe")); got != "sup-1" {
		t.Fatalf("after rollback trckflo.exe = %q", got)
	}
}

func TestExeRejectsBadChecksum(t *testing.T) {
	gh := newFakeGitHub(t)
	gh.publish("v0.7.1", map[string]string{"trckflo.exe": "sup-1"})
	gh.assets["v0.7.1/trckflo-v0.7.1-windows-x64.zip.sha256"] = []byte(strings.Repeat("0", 64))
	r := newExe(t, gh, &recorder{})
	err := r.Pull(context.Background(), v1)
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("want sha256 mismatch, got %v", err)
	}
	if _, err := os.Stat(r.releaseDir(v1)); !os.IsNotExist(err) {
		t.Fatal("unverified release was cached")
	}
	if err := r.Apply(context.Background(), v1); err == nil {
		t.Fatal("apply of a release that was never verified must fail")
	}
}

func TestExeRejectsZipSlip(t *testing.T) {
	gh := newFakeGitHub(t)
	gh.publish("v0.7.1", map[string]string{"../evil.exe": "x"})
	r := newExe(t, gh, &recorder{})
	if err := r.Pull(context.Background(), v1); err == nil {
		t.Fatal("zip entry outside the release was accepted")
	}
}

func TestExeNeedsToken(t *testing.T) {
	gh := newFakeGitHub(t)
	gh.publish("v0.7.1", map[string]string{"trckflo.exe": "sup-1"})
	r := newExe(t, gh, &recorder{})
	r.Token = ""
	if err := r.Pull(context.Background(), v1); err == nil {
		t.Fatal("private release downloaded without a token")
	}
}

func TestExeSingleFileFromURL(t *testing.T) {
	body := []byte("edge-exe")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0.7.1/app.exe":
			w.Write(body)
		case "/v0.7.1/app.exe.sha256":
			fmt.Fprintf(w, "%s\n", sum(body))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	rec := &recorder{}
	dir := t.TempDir()
	r := &Exe{InstallDir: dir, CacheDir: filepath.Join(dir, ".deploy-agent"), ExeName: "app.exe",
		AssetURL: srv.URL + "/{tag}/app.exe", Service: "app", Run: rec.run}
	if err := r.Pull(context.Background(), v1); err != nil {
		t.Fatal(err)
	}
	if err := r.Apply(context.Background(), v1); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(dir, "app.exe")); got != "edge-exe" {
		t.Fatalf("app.exe = %q", got)
	}
	if len(rec.calls) != 2 {
		t.Fatalf("service calls = %v", rec.calls)
	}
}

func TestExeRejectsUnsafeTag(t *testing.T) {
	r := &Exe{CacheDir: t.TempDir()}
	if err := r.Pull(context.Background(), desired.Release{GitSHA: v1.GitSHA, ImageTag: "../x"}); err == nil {
		t.Fatal("unsafe tag accepted")
	}
}

func TestServiceCommand(t *testing.T) {
	if got := serviceCommand("linux", "stop", "trckflo"); strings.Join(got, " ") != "systemctl stop trckflo" {
		t.Fatalf("linux = %v", got)
	}
	got := serviceCommand("windows", "start", "trckflo")
	if got[0] != "powershell.exe" || !strings.Contains(got[len(got)-1], "Start-Service -Name 'trckflo'") {
		t.Fatalf("windows = %v", got)
	}
	if serviceCommand("windows", "stop", "") != nil {
		t.Fatal("empty service must give no command")
	}
}

func TestParseSum(t *testing.T) {
	h := strings.Repeat("ab", 32)
	for _, in := range []string{h, h + "  file.zip\n", strings.ToUpper(h) + "\r\n"} {
		if got, err := parseSum([]byte(in)); err != nil || got != h {
			t.Fatalf("parseSum(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := parseSum([]byte("nothex")); err == nil {
		t.Fatal("bad sum accepted")
	}
}
