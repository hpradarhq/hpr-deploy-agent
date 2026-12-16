package runtime

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"strings"
	"time"

	"github.com/ngtrthanh/deploy-agent/internal/desired"
)

// maxAssetBytes bounds a downloaded release asset (and the total unpacked size).
const maxAssetBytes = 1 << 30

var safeTag = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
var safeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,127}$`)

// Exe deploys a native executable (or a zip of executables) that runs directly on
// the host, for example as a Windows service. Releases are downloaded once into
// CacheDir/releases/<tag>, verified against their published sha256, then copied
// over InstallDir while the app is stopped. Files that get overwritten are copied
// to CacheDir/previous first, so the last install can be restored by hand.
type Exe struct {
	InstallDir string
	CacheDir   string
	// ExeName is the file name inside InstallDir for a single-file (non-zip) asset.
	ExeName string

	// Either AssetURL (template) or GitHubRepo + AssetName (template).
	// Templates accept {tag} and {sha}.
	AssetURL   string
	GitHubRepo string
	AssetName  string
	GitHubAPI  string
	Token      string

	Service      string
	StopCommand  []string
	StartCommand []string

	Client *http.Client
	// Run executes a stop/start command. Tests replace it.
	Run func(ctx context.Context, argv []string) error
}

func (r *Exe) releaseDir(rel desired.Release) string {
	return filepath.Join(r.CacheDir, "releases", rel.ImageTag)
}

func expand(tmpl string, rel desired.Release) string {
	return strings.NewReplacer("{tag}", rel.ImageTag, "{sha}", rel.GitSHA).Replace(tmpl)
}

// Pull downloads and verifies the release, unless it is already in the cache.
func (r *Exe) Pull(ctx context.Context, rel desired.Release) error {
	if !safeTag.MatchString(rel.ImageTag) {
		return fmt.Errorf("release tag %q is not safe for a file path", rel.ImageTag)
	}
	dir := r.releaseDir(rel)
	if b, err := os.ReadFile(filepath.Join(r.CacheDir, "releases", rel.ImageTag+".ok")); err == nil && strings.TrimSpace(string(b)) != "" {
		if _, err := os.Stat(dir); err == nil {
			log.Printf("release %s already cached", rel.ImageTag)
			return nil
		}
	}

	name, assetURL, sumURL, err := r.locate(ctx, rel)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(r.CacheDir, "releases"), 0o755); err != nil {
		return fmt.Errorf("create cache: %w", err)
	}
	sumBody, err := r.fetch(ctx, sumURL, 4096)
	if err != nil {
		return fmt.Errorf("download sha256: %w", err)
	}
	want, err := parseSum(sumBody)
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Join(r.CacheDir, "releases"), ".download-*")
	if err != nil {
		return fmt.Errorf("create download file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	got, err := r.download(ctx, assetURL, tmp)
	tmp.Close()
	if err != nil {
		return fmt.Errorf("download %s: %w", name, err)
	}
	if got != want {
		return fmt.Errorf("sha256 mismatch for %s: got %s, want %s", name, got, want)
	}

	stage, err := os.MkdirTemp(filepath.Join(r.CacheDir, "releases"), ".stage-*")
	if err != nil {
		return fmt.Errorf("create stage dir: %w", err)
	}
	defer os.RemoveAll(stage)
	if strings.HasSuffix(strings.ToLower(name), ".zip") {
		if err := unzip(tmpPath, stage); err != nil {
			return err
		}
	} else {
		if r.ExeName == "" {
			return errors.New("runtime.exe_name is required for a non-zip asset")
		}
		if err := copyFile(tmpPath, filepath.Join(stage, r.ExeName)); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("clear old cache: %w", err)
	}
	if err := os.Rename(stage, dir); err != nil {
		return fmt.Errorf("commit cache: %w", err)
	}
	if err := os.WriteFile(dir+".ok", []byte(got+"\n"), 0o644); err != nil {
		return fmt.Errorf("mark cache: %w", err)
	}
	log.Printf("release %s downloaded and verified (sha256 %s)", rel.ImageTag, got)
	return nil
}

// Apply stops the app, copies the cached release over InstallDir and starts it.
func (r *Exe) Apply(ctx context.Context, rel desired.Release) error {
	dir := r.releaseDir(rel)
	files, err := listFiles(dir)
	if err != nil {
		return fmt.Errorf("read cached release %s: %w", rel.ImageTag, err)
	}
	if len(files) == 0 {
		return fmt.Errorf("cached release %s is empty", rel.ImageTag)
	}
	if err := r.control(ctx, "stop"); err != nil {
		return err
	}

	backup := filepath.Join(r.CacheDir, "previous")
	if err := os.RemoveAll(backup); err != nil {
		return fmt.Errorf("clear backup: %w", err)
	}
	var written []string
	restore := func() {
		for _, rp := range written {
			old := filepath.Join(backup, rp)
			if _, err := os.Stat(old); err == nil {
				_ = replaceFile(old, filepath.Join(r.InstallDir, rp))
			}
		}
	}
	for _, rp := range files {
		dst := filepath.Join(r.InstallDir, rp)
		if _, err := os.Stat(dst); err == nil {
			if err := copyFile(dst, filepath.Join(backup, rp)); err != nil {
				restore()
				_ = r.control(ctx, "start")
				return fmt.Errorf("back up %s: %w", rp, err)
			}
		}
		if err := replaceFile(filepath.Join(dir, rp), dst); err != nil {
			restore()
			_ = r.control(ctx, "start")
			return fmt.Errorf("install %s: %w", rp, err)
		}
		written = append(written, rp)
	}
	return r.control(ctx, "start")
}

func (r *Exe) control(ctx context.Context, action string) error {
	argv := r.StopCommand
	if action == "start" {
		argv = r.StartCommand
	}
	if len(argv) == 0 {
		argv = serviceCommand(goruntime.GOOS, action, r.Service)
	}
	if len(argv) == 0 {
		return fmt.Errorf("no %s command: set runtime.service or runtime.%s_command", action, action)
	}
	run := r.Run
	if run == nil {
		run = runCommand
	}
	if err := run(ctx, argv); err != nil {
		return fmt.Errorf("%s app: %w", action, err)
	}
	return nil
}

func serviceCommand(goos, action, service string) []string {
	if service == "" {
		return nil
	}
	if goos == "windows" {
		verb := "Stop-Service -Force"
		if action == "start" {
			verb = "Start-Service"
		}
		// Service names are validated by config; Stop-Service waits until stopped.
		return []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
			fmt.Sprintf("%s -Name '%s' -ErrorAction Stop", verb, service)}
	}
	return []string{"systemctl", action, service}
}

func runCommand(ctx context.Context, argv []string) error {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// locate returns the asset name, its download URL and the URL of its .sha256 file.
func (r *Exe) locate(ctx context.Context, rel desired.Release) (string, string, string, error) {
	if r.AssetURL != "" {
		u := expand(r.AssetURL, rel)
		return filepath.Base(u), u, u + ".sha256", nil
	}
	name := expand(r.AssetName, rel)
	api := strings.TrimRight(r.GitHubAPI, "/")
	if api == "" {
		api = "https://api.github.com"
	}
	body, err := r.fetch(ctx, fmt.Sprintf("%s/repos/%s/releases/tags/%s", api, r.GitHubRepo, rel.ImageTag), 4<<20)
	if err != nil {
		return "", "", "", fmt.Errorf("find GitHub release %s: %w", rel.ImageTag, err)
	}
	var release struct {
		Assets []struct {
			Name string `json:"name"`
			URL  string `json:"url"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(body, &release); err != nil {
		return "", "", "", fmt.Errorf("decode GitHub release: %w", err)
	}
	var asset, sum string
	for _, a := range release.Assets {
		switch a.Name {
		case name:
			asset = a.URL
		case name + ".sha256":
			sum = a.URL
		}
	}
	if asset == "" || sum == "" {
		return "", "", "", fmt.Errorf("release %s must contain %s and %s.sha256", rel.ImageTag, name, name)
	}
	return name, asset, sum, nil
}

func (r *Exe) get(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if r.GitHubRepo != "" {
		// GitHub API asset URLs return the file itself with this Accept header.
		if strings.Contains(url, "/releases/assets/") {
			req.Header.Set("Accept", "application/octet-stream")
		} else {
			req.Header.Set("Accept", "application/vnd.github+json")
		}
	}
	if r.Token != "" {
		// Go drops this header when GitHub redirects to its storage host.
		req.Header.Set("Authorization", "Bearer "+r.Token)
	}
	client := r.Client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Minute}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return resp, nil
}

func (r *Exe) fetch(ctx context.Context, url string, limit int64) ([]byte, error) {
	resp, err := r.get(ctx, url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, limit))
}

func (r *Exe) download(ctx context.Context, url string, w io.Writer) (string, error) {
	resp, err := r.get(ctx, url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(resp.Body, maxAssetBytes+1))
	if err != nil {
		return "", err
	}
	if n > maxAssetBytes {
		return "", errors.New("asset is larger than 1 GiB")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// parseSum reads "<hex>" or "<hex>  <file>" (sha256sum and Get-FileHash style).
func parseSum(b []byte) (string, error) {
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return "", errors.New("sha256 file is empty")
	}
	s := strings.ToLower(f[0])
	if len(s) != 64 {
		return "", fmt.Errorf("sha256 file does not start with a 64-character hash")
	}
	if _, err := hex.DecodeString(s); err != nil {
		return "", fmt.Errorf("sha256 file has a bad hash: %w", err)
	}
	return s, nil
}

func unzip(src, dst string) error {
	zr, err := zip.OpenReader(src)
	if err != nil {
		return fmt.Errorf("open zip: %w", err)
	}
	defer zr.Close()
	var total int64
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		name := filepath.FromSlash(strings.ReplaceAll(f.Name, `\`, "/"))
		if !f.Mode().IsRegular() || !filepath.IsLocal(name) {
			return fmt.Errorf("zip entry %q is not a plain relative file", f.Name)
		}
		for _, part := range strings.Split(filepath.ToSlash(name), "/") {
			if !safeName.MatchString(part) {
				return fmt.Errorf("zip entry %q has an unsafe name", f.Name)
			}
		}
		total += int64(f.UncompressedSize64)
		if total > maxAssetBytes {
			return errors.New("zip unpacks to more than 1 GiB")
		}
		if err := extract(f, filepath.Join(dst, name)); err != nil {
			return fmt.Errorf("extract %s: %w", f.Name, err)
		}
	}
	return nil
}

func extract(f *zip.File, path string) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, io.LimitReader(rc, int64(f.UncompressedSize64)+1)); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func listFiles(root string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			files = append(files, rel)
		}
		return nil
	})
	return files, err
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// replaceFile writes src next to dst, then swaps it in. Windows can hold a file
// for a moment after its process exits, so the swap is retried for a while.
func replaceFile(src, dst string) error {
	tmp := dst + ".deploy-new"
	if err := copyFile(src, tmp); err != nil {
		return err
	}
	var err error
	for i := 0; i < 20; i++ {
		if err = os.Rename(tmp, dst); err == nil {
			return nil
		}
		if goruntime.GOOS == "windows" {
			if rmErr := os.Remove(dst); rmErr == nil || errors.Is(rmErr, os.ErrNotExist) {
				if err = os.Rename(tmp, dst); err == nil {
					return nil
				}
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	os.Remove(tmp)
	return err
}
