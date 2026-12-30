package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// updateNewSuffix / updateBackupSuffix 是自更新时放在可执行文件旁边的临时文件后缀。
	// 必须在同一目录，保证 rename 是同卷原子操作。
	updateNewSuffix    = ".new"
	updateBackupSuffix = ".old"

	updateMaxDownloadBytes  = 200 << 20 // 更新包下载上限
	updateMaxBinaryBytes    = 150 << 20 // 包内单个二进制解压上限
	updateChecksumsMaxBytes = 1 << 20   // sha256sums.txt 读取上限
	updateChecksumAssetName = "sha256sums.txt"
	updateDownloadTimeout   = 10 * time.Minute
	updateCheckTimeout      = 15 * time.Second
)

// appUpdateRunning 防止并发检查/执行更新
var appUpdateRunning atomic.Bool

type GitHubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
	Digest             string `json:"digest"`
}

type GitHubRelease struct {
	TagName string        `json:"tag_name"`
	Assets  []GitHubAsset `json:"assets"`
}

// updateProgressDialog 下载进度弹窗的跨平台抽象。
type updateProgressDialog interface {
	Update(downloaded, total int64)
	// Canceled 在用户点击取消/关闭弹窗时关闭，下载据此中止。
	Canceled() <-chan struct{}
	Close()
}

// noopUpdateProgressDialog 在没有可用弹窗实现时使用（进度仍显示在托盘菜单上）。
type noopUpdateProgressDialog struct{}

func (noopUpdateProgressDialog) Update(_, _ int64) {}
func (noopUpdateProgressDialog) Canceled() <-chan struct{} {
	return nil // 永远不会触发取消
}
func (noopUpdateProgressDialog) Close() {}

// updateProgressPercent 根据已下载/总字节数计算 0-100 的百分比。
func updateProgressPercent(downloaded, total int64) int {
	if downloaded < 0 {
		downloaded = 0
	}
	if total <= 0 {
		return 0
	}
	percent := int(downloaded * 100 / total)
	if percent > 100 {
		percent = 100
	}
	return percent
}

// updateProgressText 生成托盘菜单/悬停提示用的完整进度文案，返回百分比与本地化文本。
func updateProgressText(downloaded, total int64) (int, string) {
	if downloaded < 0 {
		downloaded = 0
	}
	if total > 0 {
		percent := updateProgressPercent(downloaded, total)
		return percent, I.TranSys("tray.more.options.check_update_progress", map[string]any{
			"Percent":    percent,
			"Downloaded": formatByteSize(downloaded),
			"Total":      formatByteSize(total),
		})
	}
	return 0, I.TranSys("tray.more.options.check_update_downloading", map[string]any{
		"Downloaded": formatByteSize(downloaded),
	})
}

// updateProgressDetail 生成进度弹窗里百分比/大小那一行的文案（标题已单独显示版本）。
func updateProgressDetail(downloaded, total int64) (int, string) {
	if downloaded < 0 {
		downloaded = 0
	}
	if total > 0 {
		percent := updateProgressPercent(downloaded, total)
		return percent, I.TranSys("msg.info.update_progress_detail", map[string]any{
			"Percent":    percent,
			"Downloaded": formatByteSize(downloaded),
			"Total":      formatByteSize(total),
		})
	}
	return 0, I.TranSys("msg.info.update_progress_detail_unknown", map[string]any{
		"Downloaded": formatByteSize(downloaded),
	})
}

// checkAppUpdate 检查并执行自更新。
// onProgress 用于展示下载进度（downloaded/total 字节，total 未知时为 0）。
// 返回 true 表示新版本已安装并已启动新实例，调用方应退出当前流程（systray.Quit）。
func checkAppUpdate(onProgress func(downloaded, total int64)) (restarting bool) {
	if !appUpdateRunning.CompareAndSwap(false, true) {
		return false // 已有更新检查在进行中
	}
	defer appUpdateRunning.Store(false)

	if version == "" {
		messageBoxAlert(AppName, I.TranSys("msg.info.update_dev_build", nil))
		return false
	}

	client := newHTTPClient(updateCheckTimeout)
	release, err := fetchLatestUpdateInfo(client, AppGitHubRepo, AppGitHubRepoApi)
	if err != nil {
		log.Println("Failed to check update:", err)
		messageBoxAlert(AppName, I.TranSys("msg.error.update.failed", map[string]any{"Error": err}))
		return false
	}

	latestVersion := strings.TrimSpace(release.TagName)
	if latestVersion == "" || !isNewerVersion(latestVersion, version) {
		messageBoxAlert(AppName, I.TranSys("msg.info.no_update", nil))
		return false
	}

	asset, err := findReleaseAsset(release.Assets, runtime.GOOS, runtime.GOARCH, latestVersion)
	if err != nil {
		log.Println("Failed to find update asset:", err)
		messageBoxAlert(AppName, I.TranSys("msg.error.update.failed", map[string]any{"Error": err}))
		return false
	}

	if !messageBoxConfirm(AppName, I.TranSys("msg.info.update_available", map[string]any{
		"Version": latestVersion,
		"Current": version,
	})) {
		return false
	}

	log.Printf("Starting update from %s to %s (asset: %s)\n", version, latestVersion, asset.Name)
	sendNotification(I.TranSys("msg.info.update_downloading", map[string]any{"Version": latestVersion}))
	downloadClient := newHTTPClient(updateDownloadTimeout)
	err = func() error {
		dialog := startUpdateProgressDialog(latestVersion)
		defer dialog.Close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			select {
			case <-dialog.Canceled():
				cancel()
			case <-ctx.Done():
			}
		}()
		progress := func(downloaded, total int64) {
			if onProgress != nil {
				onProgress(downloaded, total)
			}
			dialog.Update(downloaded, total)
		}
		return performUpdate(ctx, downloadClient, *release, *asset, progress)
	}()
	if err != nil {
		if errors.Is(err, context.Canceled) {
			log.Println("Update canceled by user")
			sendNotification(I.TranSys("msg.info.update_canceled", nil))
			return false
		}
		log.Println("Failed to update:", err)
		messageBoxAlert(AppName, I.TranSys("msg.error.update.failed", map[string]any{"Error": err}))
		return false
	}
	log.Println("Update installed, new instance launched:", latestVersion)
	return true
}

// fetchLatestUpdateInfo 优先从最新 release 的 version.txt 获取版本号并据此拼出
// 下载/校验文件地址（不消耗 GitHub API 限流）；version.txt 不存在或请求失败时
// 回退 GitHub releases/latest API 获取完整 assets 元数据。
func fetchLatestUpdateInfo(client *http.Client, repoBase, apiBase string) (*GitHubRelease, error) {
	if tag, err := fetchVersionFromTxt(client, repoBase); err == nil {
		return releaseFromVersionTxt(repoBase, tag), nil
	} else {
		log.Println("Failed to read version.txt, falling back to GitHub API:", err)
	}
	return fetchLatestRelease(client, apiBase)
}

// fetchVersionFromTxt 读取 releases/latest/download/version.txt（GitHub 会自动重定向到
// 最新 release 的 version.txt 附件）。文件内容就是 release tag，如 v1.2.1。
func fetchVersionFromTxt(client *http.Client, repoBase string) (string, error) {
	versionURL := strings.TrimRight(repoBase, "/") + "/releases/latest/download/version.txt"
	req, err := http.NewRequest(http.MethodGet, versionURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", AppName)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	if err != nil {
		return "", err
	}
	tag := strings.TrimSpace(string(raw))
	if tag == "" || strings.ContainsAny(tag, " \t\r\n/") {
		return "", fmt.Errorf("invalid version.txt content: %q", tag)
	}
	return tag, nil
}

// releaseFromVersionTxt 用例行命名规则由 tag 拼出当前平台 zip 与 sha256sums.txt 的地址，
// 与 release workflow 产出的附件名保持一致。
func releaseFromVersionTxt(repoBase, tag string) *GitHubRelease {
	downloadBase := strings.TrimRight(repoBase, "/") + "/releases/download/" + url.PathEscape(tag) + "/"
	assetName := fmt.Sprintf("gohomo-%s-%s-%s.zip", runtime.GOOS, runtime.GOARCH, tag)
	return &GitHubRelease{
		TagName: tag,
		Assets: []GitHubAsset{
			{Name: assetName, BrowserDownloadURL: downloadBase + assetName},
			{Name: updateChecksumAssetName, BrowserDownloadURL: downloadBase + updateChecksumAssetName},
		},
	}
}

// fetchLatestRelease 获取仓库最新 release（包含 assets）。
// apiBase 单独传入，便于测试使用本地 httptest 服务。
func fetchLatestRelease(client *http.Client, apiBase string) (*GitHubRelease, error) {
	url := strings.TrimRight(apiBase, "/") + "/releases/latest"
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	// GitHub API 拒绝无 UA 的请求
	req.Header.Set("User-Agent", AppName)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	var release GitHubRelease
	if err = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&release); err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	return &release, nil
}

// findReleaseAsset 按发布流程的命名规则定位当前平台对应的便携包：
// gohomo-<goos>-<goarch>-<tag>.zip
func findReleaseAsset(assets []GitHubAsset, goos, goarch, tag string) (*GitHubAsset, error) {
	expected := fmt.Sprintf("gohomo-%s-%s-%s.zip", goos, goarch, tag)
	for i := range assets {
		if assets[i].Name == expected && assets[i].BrowserDownloadURL != "" {
			asset := assets[i]
			return &asset, nil
		}
	}
	return nil, fmt.Errorf("update package not found for %s/%s: %s", goos, goarch, expected)
}

// performUpdate 下载更新包、校验 SHA-256、解压出新二进制并替换重启。
// ctx 被取消（用户点击取消）时中止下载，不执行替换与重启。
func performUpdate(ctx context.Context, client *http.Client, release GitHubRelease, asset GitHubAsset, onProgress func(downloaded, total int64)) error {
	exePath, err := currentExecutablePath()
	if err != nil {
		return err
	}
	if tempDir == "" {
		return errors.New("temp directory is unavailable")
	}
	if err = os.MkdirAll(tempDir, 0755); err != nil {
		return err
	}

	zipPath := filepath.Join(tempDir, "update.zip")
	defer os.Remove(zipPath)

	log.Println("Downloading update package:", asset.BrowserDownloadURL)
	if err = downloadUpdatePackage(ctx, client, asset.BrowserDownloadURL, zipPath, asset.Size, onProgress); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}

	expected, err := expectedUpdateSHA256(ctx, client, release, asset)
	if err != nil {
		return err
	}
	if err = verifyFileSHA256(zipPath, expected); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}

	newPath := exePath + updateNewSuffix
	if err = extractUpdateBinary(zipPath, newPath, filepath.Base(exePath)); err != nil {
		_ = os.Remove(newPath)
		return err
	}
	if err = ctx.Err(); err != nil {
		_ = os.Remove(newPath)
		return err
	}
	if err = installUpdateAndRestart(exePath, newPath); err != nil {
		_ = os.Remove(newPath)
		return err
	}
	return nil
}

// expectedUpdateSHA256 优先使用 GitHub API 返回的 asset digest；旧版本或缺失时
// 回退下载同一 release 的 sha256sums.txt 查找对应文件校验值。
func expectedUpdateSHA256(ctx context.Context, client *http.Client, release GitHubRelease, asset GitHubAsset) (string, error) {
	if sum, ok := parseDigestSHA256(asset.Digest); ok {
		return sum, nil
	}

	var sumsURL string
	for _, a := range release.Assets {
		if a.Name == updateChecksumAssetName && a.BrowserDownloadURL != "" {
			sumsURL = a.BrowserDownloadURL
			break
		}
	}
	if sumsURL == "" {
		return "", errors.New("update package has no SHA-256 checksum")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sumsURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", AppName)
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("download %s: %w", updateChecksumAssetName, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download %s: HTTP %d", updateChecksumAssetName, resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, updateChecksumsMaxBytes+1))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", updateChecksumAssetName, err)
	}
	if len(raw) > updateChecksumsMaxBytes {
		return "", fmt.Errorf("%s is too large", updateChecksumAssetName)
	}

	sum, ok := parseChecksums(string(raw))[asset.Name]
	if !ok {
		return "", fmt.Errorf("checksum for %s not found in %s", asset.Name, updateChecksumAssetName)
	}
	return sum, nil
}

// parseDigestSHA256 解析 GitHub release asset 的 digest 字段，格式为 "sha256:<hex>"。
func parseDigestSHA256(digest string) (string, bool) {
	digest = strings.TrimSpace(digest)
	const prefix = "sha256:"
	if len(digest) <= len(prefix) || !strings.EqualFold(digest[:len(prefix)], prefix) {
		return "", false
	}
	sum := strings.ToLower(strings.TrimSpace(digest[len(prefix):]))
	if !isSHA256Hex(sum) {
		return "", false
	}
	return sum, true
}

// parseChecksums 解析 sha256sum 格式的校验文件，返回 文件名 → 小写十六进制 SHA-256。
func parseChecksums(text string) map[string]string {
	sums := make(map[string]string)
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 2 {
			continue
		}
		sum := strings.ToLower(fields[0])
		if !isSHA256Hex(sum) {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		if name != "" {
			sums[name] = sum
		}
	}
	return sums
}

func isSHA256Hex(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// downloadUpdatePackage 下载更新包到 dest，并限制最大体积。
// onProgress 按约 200ms 节流回调已下载/总字节数，下载完成后保证回调一次最终值。
func downloadUpdatePackage(ctx context.Context, client *http.Client, url, dest string, expectedSize int64, onProgress func(downloaded, total int64)) error {
	if expectedSize > updateMaxDownloadBytes {
		return fmt.Errorf("update package is too large: %d bytes", expectedSize)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", AppName)

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download update package: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download update package: HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > updateMaxDownloadBytes {
		return fmt.Errorf("update package is too large: %d bytes", resp.ContentLength)
	}

	f, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}

	total := resp.ContentLength
	if total <= 0 {
		total = expectedSize
	}
	if onProgress != nil {
		onProgress(0, total)
	}
	pw := &progressWriter{dst: f, total: total, report: onProgress}
	written, copyErr := io.Copy(pw, io.LimitReader(resp.Body, updateMaxDownloadBytes+1))
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(dest)
		return fmt.Errorf("download update package: %w", copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(dest)
		return closeErr
	}
	if written > updateMaxDownloadBytes {
		_ = os.Remove(dest)
		return fmt.Errorf("update package exceeds %d bytes", updateMaxDownloadBytes)
	}
	if resp.ContentLength > 0 && written != resp.ContentLength {
		_ = os.Remove(dest)
		return fmt.Errorf("incomplete download: got %d bytes, want %d", written, resp.ContentLength)
	}
	if expectedSize > 0 && written != expectedSize {
		_ = os.Remove(dest)
		return fmt.Errorf("update package size mismatch: got %d bytes, want %d", written, expectedSize)
	}
	if onProgress != nil {
		onProgress(written, total)
	}
	return nil
}

// progressWriter 在写入过程中节流上报下载进度，避免频繁刷新托盘菜单。
type progressWriter struct {
	dst        io.Writer
	total      int64
	written    int64
	lastReport time.Time
	report     func(downloaded, total int64)
}

func (w *progressWriter) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	w.written += int64(n)
	if w.report != nil && (w.lastReport.IsZero() || time.Since(w.lastReport) >= 200*time.Millisecond) {
		w.lastReport = time.Now()
		w.report(w.written, w.total)
	}
	return n, err
}

// verifyFileSHA256 校验文件 SHA-256 是否与 expected 一致。
func verifyFileSHA256(path, expected string) error {
	expected = strings.ToLower(strings.TrimSpace(expected))
	if !isSHA256Hex(expected) {
		return errors.New("invalid expected SHA-256 checksum")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return err
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if actual != expected {
		return fmt.Errorf("SHA-256 mismatch: got %s, want %s", actual, expected)
	}
	return nil
}

// extractUpdateBinary 从更新 zip 中只提取根目录下的目标二进制到 destPath。
// 不按条目路径解压，避免 zip slip；还校验可执行文件头，防止坏文件替换主程序。
func extractUpdateBinary(zipPath, destPath, binaryName string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("open update package: %w", err)
	}
	defer zr.Close()

	var target *zip.File
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		name := strings.TrimPrefix(filepath.ToSlash(f.Name), "./")
		if name == binaryName {
			target = f
			break
		}
	}
	if target == nil {
		return fmt.Errorf("binary %q not found in update package", binaryName)
	}
	if target.UncompressedSize64 > updateMaxBinaryBytes {
		return fmt.Errorf("binary in update package is too large: %d bytes", target.UncompressedSize64)
	}

	src, err := target.Open()
	if err != nil {
		return fmt.Errorf("open %s in update package: %w", binaryName, err)
	}
	defer src.Close()

	dst, err := os.OpenFile(destPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0755)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(dst, io.LimitReader(src, updateMaxBinaryBytes+1))
	closeErr := dst.Close()
	if copyErr != nil {
		_ = os.Remove(destPath)
		return fmt.Errorf("extract %s: %w", binaryName, copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(destPath)
		return closeErr
	}
	if n > updateMaxBinaryBytes {
		_ = os.Remove(destPath)
		return fmt.Errorf("binary in update package exceeds %d bytes", updateMaxBinaryBytes)
	}
	if err = validateExecutableHeader(destPath, binaryName); err != nil {
		_ = os.Remove(destPath)
		return err
	}
	if err = os.Chmod(destPath, 0755); err != nil {
		_ = os.Remove(destPath)
		return err
	}
	return nil
}

func validateExecutableHeader(path, binaryName string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	head := make([]byte, 4)
	if _, err = io.ReadFull(f, head); err != nil {
		return fmt.Errorf("read %s: %w", binaryName, err)
	}
	if strings.HasSuffix(strings.ToLower(binaryName), ".exe") {
		if !bytes.HasPrefix(head, []byte("MZ")) {
			return fmt.Errorf("%s is not a valid Windows executable", binaryName)
		}
		return nil
	}
	if !bytes.HasPrefix(head, []byte{0x7f, 'E', 'L', 'F'}) {
		return fmt.Errorf("%s is not a valid Linux executable", binaryName)
	}
	return nil
}

// isNewerVersion 判断 latest 是否比 current 新。支持 v1.2.3 / 1.2.3 / 预发布后缀；
// 遇到无法解析的非标准版本号时沿用旧行为：只要标签不同就视为可更新。
func isNewerVersion(latest, current string) bool {
	latest = strings.TrimSpace(latest)
	current = strings.TrimSpace(current)
	if latest == "" || current == "" || latest == current {
		return false
	}
	ln, lok := parseSemver(latest)
	cn, cok := parseSemver(current)
	if !lok || !cok {
		return true
	}
	for i := range ln.nums {
		if ln.nums[i] != cn.nums[i] {
			return ln.nums[i] > cn.nums[i]
		}
	}
	if ln.pre == cn.pre {
		return false
	}
	if ln.pre == "" {
		return true // 正式版 > 同号预发布版
	}
	if cn.pre == "" {
		return false
	}
	return ln.pre > cn.pre
}

type semver struct {
	nums [3]int
	pre  string
}

func parseSemver(raw string) (semver, bool) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return semver{}, false
	}
	if v[0] == 'v' || v[0] == 'V' {
		v = v[1:]
	}
	if i := strings.IndexByte(v, '+'); i >= 0 {
		v = v[:i]
	}
	var pre string
	if i := strings.IndexByte(v, '-'); i >= 0 {
		pre = v[i+1:]
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) == 0 || len(parts) > 3 {
		return semver{}, false
	}
	var out semver
	for i, p := range parts {
		if p == "" {
			return semver{}, false
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return semver{}, false
		}
		out.nums[i] = n
	}
	out.pre = pre
	return out, true
}

// currentExecutablePath 返回当前程序真实路径（解析符号链接），更新替换目标必须落在真实文件上。
func currentExecutablePath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		return resolved, nil
	}
	return exe, nil
}

// cleanupUpdateLeftovers 清理上次更新失败可能遗留的 .new 文件（启动时调用）。
func cleanupUpdateLeftovers() {
	exePath, err := currentExecutablePath()
	if err != nil {
		return
	}
	if err := os.Remove(exePath + updateNewSuffix); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Println("Failed to remove leftover update file:", err)
	}
}

// cleanupUpdateBackup 清理旧版本备份 .old（新版本启动时调用）。
// 旧进程刚释放单实例锁时可能还没完全退出，Windows 上会短暂占用 .old，
// 因此最多重试 5 秒再放弃。
func cleanupUpdateBackup() {
	exePath, err := currentExecutablePath()
	if err != nil {
		return
	}
	backupPath := exePath + updateBackupSuffix
	for attempt := 0; attempt < 25; attempt++ {
		err = os.Remove(backupPath)
		if err == nil {
			log.Println("Removed previous version backup:", backupPath)
			return
		}
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		if attempt == 24 {
			log.Println("Failed to remove previous version backup:", err)
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// updateRestartEnv 返回启动新实例时使用的环境变量，去掉旧进程设置过的代理变量，
// 避免重启瞬间新进程误用指向旧核心端口的代理。
func updateRestartEnv() []string {
	env := os.Environ()
	filtered := make([]string, 0, len(env))
	for _, item := range env {
		key, _, _ := strings.Cut(item, "=")
		skip := false
		for _, proxyKey := range proxyEnvVars {
			if strings.EqualFold(key, proxyKey) {
				skip = true
				break
			}
		}
		if !skip {
			filtered = append(filtered, item)
		}
	}
	return filtered
}
