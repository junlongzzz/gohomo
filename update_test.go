package main

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestIsNewerVersion(t *testing.T) {
	cases := []struct {
		latest, current string
		want            bool
	}{
		{"v1.2.1", "v1.2.0", true},
		{"v1.10.0", "v1.9.9", true},
		{"v1.2.1", "v1.2.1", false},
		{"v1.2.0", "v1.2.1", false},
		{"1.3.0", "v1.2.9", true},
		{"v1.2.1", "1.2.0", true},
		{"v1.3.0", "v1.3.0-beta.1", true},
		{"v1.3.0-beta.1", "v1.3.0", false},
		{"v1.3.0-rc.2", "v1.3.0-beta.1", true},
		{"v1.2", "v1.2.0", false},
		{"", "v1.2.0", false},
		{"v1.2.1", "", false},
		{"nightly", "v1.2.0", true},
	}
	for _, c := range cases {
		if got := isNewerVersion(c.latest, c.current); got != c.want {
			t.Errorf("isNewerVersion(%q, %q) = %v, want %v", c.latest, c.current, got, c.want)
		}
	}
}

func TestParseDigestSHA256(t *testing.T) {
	sum := strings.Repeat("a", 64)
	if got, ok := parseDigestSHA256("sha256:" + strings.ToUpper(sum)); !ok || got != sum {
		t.Fatalf("parseDigestSHA256 = %q, %v", got, ok)
	}
	for _, bad := range []string{"", "sha256:", "sha512:" + sum, "sha256:xyz"} {
		if _, ok := parseDigestSHA256(bad); ok {
			t.Errorf("parseDigestSHA256(%q) unexpectedly ok", bad)
		}
	}
}

func TestParseChecksums(t *testing.T) {
	h1 := strings.Repeat("1", 64)
	h2 := strings.Repeat("2", 64)
	text := fmt.Sprintf("%s  gohomo-windows-amd64-v1.2.1.zip\n%s *gohomo-linux-amd64-v1.2.1.zip\r\ninvalid line\n", h1, h2)
	sums := parseChecksums(text)
	if sums["gohomo-windows-amd64-v1.2.1.zip"] != h1 {
		t.Errorf("missing windows checksum: %v", sums)
	}
	if sums["gohomo-linux-amd64-v1.2.1.zip"] != h2 {
		t.Errorf("missing linux checksum: %v", sums)
	}
	if len(sums) != 2 {
		t.Errorf("unexpected checksum count: %v", sums)
	}
}

func TestFindReleaseAsset(t *testing.T) {
	tag := "v1.2.2"
	assets := []GitHubAsset{
		{Name: "gohomo-windows-amd64-v1.2.2.zip", BrowserDownloadURL: "https://example.com/win.zip"},
		{Name: "sha256sums.txt", BrowserDownloadURL: "https://example.com/sums"},
	}
	asset, err := findReleaseAsset(assets, "windows", "amd64", tag)
	if err != nil || asset.Name != "gohomo-windows-amd64-v1.2.2.zip" {
		t.Fatalf("findReleaseAsset = %+v, %v", asset, err)
	}
	if _, err := findReleaseAsset(assets, "linux", "amd64", tag); err == nil {
		t.Fatal("expected error for missing asset")
	}
}

func TestVerifyFileSHA256(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pkg.zip")
	data := []byte("update package bytes")
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	expected := hex.EncodeToString(sum[:])
	if err := verifyFileSHA256(path, expected); err != nil {
		t.Fatalf("verifyFileSHA256 failed: %v", err)
	}
	if err := verifyFileSHA256(path, strings.Repeat("0", 64)); err == nil {
		t.Fatal("expected mismatch error")
	}
	if err := verifyFileSHA256(path, "bad"); err == nil {
		t.Fatal("expected invalid checksum error")
	}
}

func writeTestZip(t *testing.T, files map[string][]byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "update.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, data := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestExtractUpdateBinary(t *testing.T) {
	exeContent := append([]byte("MZ"), []byte("fake executable")...)
	zipPath := writeTestZip(t, map[string][]byte{
		"gohomo.exe":        exeContent,
		"nested/gohomo.exe": []byte("MZwrong"),
		"icon.png":          []byte("png"),
	})
	dest := filepath.Join(t.TempDir(), "gohomo.exe.new")
	if err := extractUpdateBinary(zipPath, dest, "gohomo.exe"); err != nil {
		t.Fatalf("extractUpdateBinary failed: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(exeContent) {
		t.Fatalf("extracted content = %q, want %q", got, exeContent)
	}
}

func TestExtractUpdateBinaryELF(t *testing.T) {
	exeContent := append([]byte{0x7f, 'E', 'L', 'F'}, []byte("fake")...)
	zipPath := writeTestZip(t, map[string][]byte{"gohomo": exeContent})
	dest := filepath.Join(t.TempDir(), "gohomo.new")
	if err := extractUpdateBinary(zipPath, dest, "gohomo"); err != nil {
		t.Fatalf("extractUpdateBinary failed: %v", err)
	}
}

func TestExtractUpdateBinaryErrors(t *testing.T) {
	zipPath := writeTestZip(t, map[string][]byte{"gohomo.exe": []byte("not-an-exe")})
	dest := filepath.Join(t.TempDir(), "gohomo.exe.new")
	if err := extractUpdateBinary(zipPath, dest, "gohomo.exe"); err == nil {
		t.Fatal("expected invalid executable header error")
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("dest should be removed after failure, stat err=%v", err)
	}

	zipPath2 := writeTestZip(t, map[string][]byte{"other.bin": []byte("MZ")})
	if err := extractUpdateBinary(zipPath2, dest, "gohomo.exe"); err == nil {
		t.Fatal("expected missing binary error")
	}
}

func TestFetchLatestUpdateInfoPrefersVersionTxt(t *testing.T) {
	apiCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest/download/version.txt":
			_, _ = w.Write([]byte("v1.4.0\n"))
		case "/releases/latest":
			apiCalls++
			http.Error(w, "API should not be called", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	release, err := fetchLatestUpdateInfo(client, server.URL, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if release.TagName != "v1.4.0" {
		t.Fatalf("tag = %q, want v1.4.0", release.TagName)
	}
	if apiCalls != 0 {
		t.Fatalf("GitHub API should not be called when version.txt works, calls=%d", apiCalls)
	}
	expectedAsset := fmt.Sprintf("gohomo-%s-%s-v1.4.0.zip", runtime.GOOS, runtime.GOARCH)
	asset, err := findReleaseAsset(release.Assets, runtime.GOOS, runtime.GOARCH, "v1.4.0")
	if err != nil || asset.Name != expectedAsset {
		t.Fatalf("asset = %+v, err = %v", asset, err)
	}
	if want := server.URL + "/releases/download/v1.4.0/" + expectedAsset; asset.BrowserDownloadURL != want {
		t.Fatalf("asset url = %q, want %q", asset.BrowserDownloadURL, want)
	}
	var sumsURL string
	for _, a := range release.Assets {
		if a.Name == updateChecksumAssetName {
			sumsURL = a.BrowserDownloadURL
		}
	}
	if want := server.URL + "/releases/download/v1.4.0/" + updateChecksumAssetName; sumsURL != want {
		t.Fatalf("sums url = %q, want %q", sumsURL, want)
	}
}

func TestFetchLatestUpdateInfoFallsBackToAPI(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest/download/version.txt":
			http.NotFound(w, r)
		case "/releases/latest":
			_ = json.NewEncoder(w).Encode(GitHubRelease{
				TagName: "v1.4.1",
				Assets: []GitHubAsset{{
					Name:               "gohomo-windows-amd64-v1.4.1.zip",
					BrowserDownloadURL: "https://example.com/a.zip",
					Digest:             "sha256:" + strings.Repeat("a", 64),
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	release, err := fetchLatestUpdateInfo(client, server.URL, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if release.TagName != "v1.4.1" || len(release.Assets) != 1 {
		t.Fatalf("unexpected release: %+v", release)
	}
}

func TestFetchVersionFromTxtRejectsInvalidContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not a tag/with slash"))
	}))
	defer server.Close()
	if _, err := fetchVersionFromTxt(&http.Client{Timeout: 5 * time.Second}, server.URL); err == nil {
		t.Fatal("expected invalid version.txt content error")
	}
}

func TestFetchLatestRelease(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/releases/latest" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if r.Header.Get("User-Agent") != AppName {
			t.Errorf("unexpected UA: %q", r.Header.Get("User-Agent"))
		}
		_ = json.NewEncoder(w).Encode(GitHubRelease{
			TagName: "v1.3.0",
			Assets: []GitHubAsset{{
				Name:               "gohomo-windows-amd64-v1.3.0.zip",
				BrowserDownloadURL: "https://example.com/a.zip",
				Digest:             "sha256:" + strings.Repeat("a", 64),
			}},
		})
	}))
	defer server.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	release, err := fetchLatestRelease(client, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if release.TagName != "v1.3.0" || len(release.Assets) != 1 {
		t.Fatalf("unexpected release: %+v", release)
	}
}

func TestFetchLatestReleaseHTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "rate limited", http.StatusForbidden)
	}))
	defer server.Close()
	if _, err := fetchLatestRelease(&http.Client{Timeout: 5 * time.Second}, server.URL); err == nil {
		t.Fatal("expected HTTP error")
	}
}

func TestDownloadUpdatePackage(t *testing.T) {
	data := []byte("zip-bytes")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(data)
	}))
	defer server.Close()

	dest := filepath.Join(t.TempDir(), "update.zip")
	var lastDownloaded, lastTotal int64
	progress := func(downloaded, total int64) {
		lastDownloaded, lastTotal = downloaded, total
	}
	if err := downloadUpdatePackage(context.Background(), &http.Client{Timeout: 5 * time.Second}, server.URL, dest, int64(len(data)), progress); err != nil {
		t.Fatalf("downloadUpdatePackage failed: %v", err)
	}
	got, _ := os.ReadFile(dest)
	if string(got) != string(data) {
		t.Fatalf("downloaded %q, want %q", got, data)
	}
	if lastDownloaded != int64(len(data)) || lastTotal != int64(len(data)) {
		t.Fatalf("final progress = %d/%d, want %d/%d", lastDownloaded, lastTotal, len(data), len(data))
	}
	if err := downloadUpdatePackage(context.Background(), &http.Client{Timeout: 5 * time.Second}, server.URL, dest, int64(len(data)+1), nil); err == nil {
		t.Fatal("expected size mismatch error")
	}
}

func TestDownloadUpdatePackageCanceled(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("data"))
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dest := filepath.Join(t.TempDir(), "update.zip")
	err := downloadUpdatePackage(ctx, &http.Client{Timeout: 5 * time.Second}, server.URL, dest, 0, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("downloadUpdatePackage error = %v, want context.Canceled", err)
	}
}

func TestFormatByteSize(t *testing.T) {
	cases := map[int64]string{
		0:        "0 B",
		512:      "512 B",
		1536:     "1.5 KB",
		10 << 20: "10.0 MB",
		3 << 29:  "1.5 GB",
	}
	for in, want := range cases {
		if got := formatByteSize(in); got != want {
			t.Errorf("formatByteSize(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestExpectedUpdateSHA256Digest(t *testing.T) {
	sum := strings.Repeat("b", 64)
	asset := GitHubAsset{Name: "gohomo-windows-amd64-v1.3.0.zip", Digest: "sha256:" + sum}
	got, err := expectedUpdateSHA256(context.Background(), &http.Client{}, GitHubRelease{}, asset)
	if err != nil || got != sum {
		t.Fatalf("got %q, %v; want %q", got, err, sum)
	}
}

func TestExpectedUpdateSHA256Fallback(t *testing.T) {
	sum := strings.Repeat("c", 64)
	asset := GitHubAsset{Name: "gohomo-windows-amd64-v1.3.0.zip"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "%s  %s\n", sum, asset.Name)
	}))
	defer server.Close()
	release := GitHubRelease{Assets: []GitHubAsset{{
		Name:               updateChecksumAssetName,
		BrowserDownloadURL: server.URL,
	}}}
	got, err := expectedUpdateSHA256(context.Background(), &http.Client{Timeout: 5 * time.Second}, release, asset)
	if err != nil || got != sum {
		t.Fatalf("got %q, %v; want %q", got, err, sum)
	}
}

func TestUpdateRestartEnvStripsProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:10808")
	t.Setenv("https_proxy", "http://127.0.0.1:10808")
	t.Setenv("GOHOMO_TEST_KEEP", "1")
	env := updateRestartEnv()
	joined := strings.Join(env, "\n")
	if strings.Contains(strings.ToLower(joined), "http_proxy=") || strings.Contains(strings.ToLower(joined), "https_proxy=") {
		t.Fatalf("proxy env should be stripped: %v", env)
	}
	if !strings.Contains(joined, "GOHOMO_TEST_KEEP=1") {
		t.Fatalf("unrelated env should be kept: %v", env)
	}
}
