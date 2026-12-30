// pack 把 task build 产出的二进制补齐发布所需文件并打成 zip 包。
// 纯 Go 实现（archive/zip），Windows / Linux 本地都能运行，不依赖系统的 zip / chmod 命令。
package main

import (
	"archive/zip"
	"bytes"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type target struct {
	dir    string // out 下的目录名，如 linux-amd64
	binary string // 二进制文件名
	linux  bool
	extras []extraFile
}

type extraFile struct {
	src  string // 仓库内相对路径
	dest string // 放进目标目录后的文件名
}

var targets = []target{
	{dir: "windows-amd64", binary: "gohomo.exe"},
	{dir: "windows-arm64", binary: "gohomo.exe"},
	{
		dir: "linux-amd64", binary: "gohomo", linux: true,
		extras: []extraFile{
			{"scripts/install-linux.sh", "install-linux.sh"},
			{"scripts/uninstall-linux.sh", "uninstall-linux.sh"},
			{"static/logo.png", "icon.png"},
		},
	},
	{
		dir: "linux-arm64", binary: "gohomo", linux: true,
		extras: []extraFile{
			{"scripts/install-linux.sh", "install-linux.sh"},
			{"scripts/uninstall-linux.sh", "uninstall-linux.sh"},
			{"static/logo.png", "icon.png"},
		},
	},
}

func main() {
	outDir := flag.String("out", "out", "build output directory")
	tag := flag.String("tag", "", "release tag, e.g. v1.1.0")
	flag.Parse()
	if *tag == "" {
		fmt.Fprintln(os.Stderr, "missing -tag")
		os.Exit(1)
	}

	for _, t := range targets {
		if err := stage(t, *outDir); err != nil {
			fmt.Fprintf(os.Stderr, "stage %s: %v\n", t.dir, err)
			os.Exit(1)
		}
		if err := archive(t, *outDir, *tag); err != nil {
			fmt.Fprintf(os.Stderr, "archive %s: %v\n", t.dir, err)
			os.Exit(1)
		}
	}

	// version.txt 与原先 release 步骤一致：内容为 tag，无结尾换行
	if err := os.WriteFile(filepath.Join(*outDir, "version.txt"), []byte(*tag), 0644); err != nil {
		fmt.Fprintln(os.Stderr, "write version.txt:", err)
		os.Exit(1)
	}
	fmt.Println("packed 4 targets for", *tag)
}

// stage 校验二进制存在，并把 Linux 附加文件复制到目标目录。
func stage(t target, outDir string) error {
	dir := filepath.Join(outDir, t.dir)
	binPath := filepath.Join(dir, t.binary)
	info, err := os.Stat(binPath)
	if err != nil {
		return fmt.Errorf("binary not found (run task build first): %w", err)
	}
	if info.IsDir() {
		return fmt.Errorf("%s is a directory", binPath)
	}
	for _, e := range t.extras {
		data, err := os.ReadFile(e.src)
		if err != nil {
			return err
		}
		mode := fs.FileMode(0644)
		if strings.HasSuffix(e.dest, ".sh") {
			mode = 0755
			// 防止 Windows 工作区把脚本转成 CRLF 后打进发布包，导致 Linux 下
			// shebang 变成 #!/usr/bin/env bash\r 而无法执行
			data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		}
		if err := os.WriteFile(filepath.Join(dir, e.dest), data, mode); err != nil {
			return err
		}
	}
	return nil
}

// archive 把目标目录打成 zip（文件位于压缩包根目录，与原先 cd 进目录后 zip . 一致）。
func archive(t target, outDir, tag string) error {
	dir := filepath.Join(outDir, t.dir)
	zipPath := filepath.Join(outDir, fmt.Sprintf("gohomo-%s-%s.zip", t.dir, tag))

	f, err := os.Create(zipPath)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(f)
	walkErr := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		header, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		header.Name = rel
		header.Method = zip.Deflate
		// 显式写入 Unix 权限位，保证在 Windows 上打出的包里 Linux 二进制和脚本带可执行位
		mode := fs.FileMode(0644)
		if strings.HasSuffix(rel, ".sh") || (t.linux && rel == t.binary) {
			mode = 0755
		}
		header.SetMode(mode)

		w, err := zw.CreateHeader(header)
		if err != nil {
			return err
		}
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(w, src)
		src.Close()
		return copyErr
	})
	closeErr := zw.Close()
	fileCloseErr := f.Close()
	if walkErr != nil {
		os.Remove(zipPath)
		return walkErr
	}
	if closeErr != nil {
		os.Remove(zipPath)
		return closeErr
	}
	return fileCloseErr
}
