//go:build linux

package main

import (
	"encoding/binary"
	"os"
	"testing"
)

// buildVFSCaps 构造内核 vfs_cap_data 的字节序列，便于覆盖各 revision。
func buildVFSCaps(revision uint32, effective bool, permittedLow, permittedHigh uint32) []byte {
	magic := revision
	if effective {
		magic |= 0x1
	}
	buf := make([]byte, 4+16)
	binary.NativeEndian.PutUint32(buf[0:4], magic)
	binary.NativeEndian.PutUint32(buf[4:8], permittedLow)
	binary.NativeEndian.PutUint32(buf[12:16], permittedHigh)
	if revision == 0x03000000 {
		buf = append(buf, make([]byte, 4)...) // rootid
	}
	return buf
}

func TestParseCapNetAdmin(t *testing.T) {
	const netAdminBit = uint32(1) << capNetAdmin
	tests := []struct {
		name string
		buf  []byte
		want bool
	}{
		{"rev2 effective with CAP_NET_ADMIN", buildVFSCaps(0x02000000, true, netAdminBit, 0), true},
		{"rev2 effective without CAP_NET_ADMIN", buildVFSCaps(0x02000000, true, 1<<10, 0), false},
		{"rev2 without effective flag", buildVFSCaps(0x02000000, false, netAdminBit, 0), false},
		{"rev1 effective with CAP_NET_ADMIN", buildVFSCaps(0x01000000, true, netAdminBit, 0), true},
		{"rev3 effective with CAP_NET_ADMIN", buildVFSCaps(0x03000000, true, netAdminBit, 0), true},
		{"rev3 effective with high-word cap only", buildVFSCaps(0x03000000, true, 0, netAdminBit), false},
		{"truncated buffer", []byte{0x01, 0x00, 0x00, 0x02, 0x00}, false},
		{"unknown revision", buildVFSCaps(0x04000000, true, netAdminBit, 0), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseCapNetAdmin(tt.buf); got != tt.want {
				t.Fatalf("parseCapNetAdmin() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestCoreHasNetAdmin 用真实内核写入的 security.capability 验证读取逻辑。
// 需要外部准备一个带 CAP_NET_ADMIN 的文件并设置 GOHOMO_TEST_CORE，未设置时跳过。
func TestCoreHasNetAdmin(t *testing.T) {
	path := os.Getenv("GOHOMO_TEST_CORE")
	if path == "" {
		t.Skip("GOHOMO_TEST_CORE not set")
	}
	old := corePath
	corePath = path
	defer func() { corePath = old }()

	if !coreHasNetAdmin() {
		t.Fatalf("coreHasNetAdmin(%q) = false, want true", path)
	}
}
