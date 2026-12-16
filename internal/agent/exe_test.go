package agent

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ngtrthanh/deploy-agent/internal/desired"
	"github.com/ngtrthanh/deploy-agent/internal/health"
	"github.com/ngtrthanh/deploy-agent/internal/runtime"
	"github.com/ngtrthanh/deploy-agent/internal/state"
)

// TestExeRuntimeEndToEnd runs the real exe runtime and HTTP health checker.
// The fake app reports, as its git_sha, whatever its installed trckflo.exe says,
// so a broken build is caught by the health check and rolled back on disk.
func TestExeRuntimeEndToEnd(t *testing.T) {
	assets := map[string][]byte{}
	publish := func(tag, exeBody string) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for _, name := range []string{"trckflo.exe", "bin/wr.exe"} {
			w, _ := zw.Create(name)
			w.Write([]byte(exeBody))
		}
		zw.Close()
		h := sha256.Sum256(buf.Bytes())
		assets["/"+tag+".zip"] = buf.Bytes()
		assets["/"+tag+".zip.sha256"] = []byte(hex.EncodeToString(h[:]))
	}
	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, ok := assets[r.URL.Path]; ok {
			w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	defer files.Close()

	dir := t.TempDir()
	install := filepath.Join(dir, "TRCKFLO")
	var running atomic.Bool
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := os.ReadFile(filepath.Join(install, "trckflo.exe"))
		if !running.Load() || err != nil {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		sha, tag, _ := strings.Cut(string(b), " ")
		json.NewEncoder(w).Encode(health.Response{Status: "ok", Service: "trckflo", GitSHA: sha, ImageTag: tag})
	}))
	defer app.Close()

	rt := &runtime.Exe{
		InstallDir: install, CacheDir: filepath.Join(dir, "cache"), AssetURL: files.URL + "/{tag}.zip",
		StopCommand: []string{"stop"}, StartCommand: []string{"start"},
		Run: func(_ context.Context, argv []string) error { running.Store(argv[0] == "start"); return nil },
	}
	st := state.FileStore{Path: filepath.Join(dir, "state.json")}
	agentFor := func(rel desired.Release) *Agent {
		return &Agent{
			App: "trckflo", Source: fakeSource{rel}, Runtime: rt,
			Health: health.NewHTTPChecker(app.URL, "trckflo", time.Second),
			Store:  st, Rollback: true, StartupTimeout: 300 * time.Millisecond, RetryInterval: 20 * time.Millisecond,
		}
	}

	good := desired.Release{GitSHA: shaOld, ImageTag: "v0.7.1"}
	bad := desired.Release{GitSHA: shaNew, ImageTag: "v0.7.2"}
	publish(good.ImageTag, good.GitSHA+" "+good.ImageTag)
	// v0.7.2 was built from the wrong commit: it reports the old SHA.
	publish(bad.ImageTag, shaOld+" "+bad.ImageTag)

	if err := agentFor(good).Once(context.Background()); err != nil {
		t.Fatalf("first install: %v", err)
	}
	a := agentFor(bad)
	if err := a.Once(context.Background()); err == nil {
		t.Fatal("broken release was accepted")
	}
	if s := a.Snapshot().DeploymentState; s != "rolled_back" {
		t.Fatalf("state = %s, want rolled_back", s)
	}
	b, _ := os.ReadFile(filepath.Join(install, "bin", "wr.exe"))
	if !strings.HasSuffix(string(b), "v0.7.1") {
		t.Fatalf("wr.exe after rollback = %q", b)
	}
	acc, err := st.Load()
	if err != nil || acc.ImageTag != "v0.7.1" {
		t.Fatalf("accepted = %+v, %v", acc, err)
	}
	if !running.Load() {
		t.Fatal("app left stopped after rollback")
	}
}
