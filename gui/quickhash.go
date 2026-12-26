//go:build windows

// quickhash.go: 片源 Quick Hash（Issue #18，桌面 GUI 版）。
//
// 与 server/main.go 的 computeQuickHash 必须逐字节一致，算法见
// docs/02-同步协议.md 第 11 节：
//   - size <= 3*QuickHashChunkSize(196608)：SHA-256(整个文件 [0,size) + uint64_be(size))
//   - size >  3*QuickHashChunkSize：SHA-256(head[0,64KiB) + mid[(size-64KiB)/2,+64KiB) + tail[size-64KiB,size) + uint64_be(size))
//
// 仅采样 3×64KiB，几十毫秒内即可区分不同片源，避免整文件哈希阻塞客户端。
// 实现只读一次文件、流式喂入 sha256，不把整个文件载入内存。
package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"os"
	"strings"
)

// QuickHashChunkSize 片源 Quick Hash 分块大小（64 KiB），与服务端常量一致。
const QuickHashChunkSize = 65536

// computeQuickHash 计算本地文件的 Quick Hash，返回 64 位小写十六进制与文件字节大小。
// 文件内容按统一算法流式喂入 sha256：
//   - size <= 3*chunk：整个文件；
//   - size >  3*chunk：head[0,chunk) + mid[(size-chunk)/2,+chunk) + tail[size-chunk,size)；
//
// 无论分支都追加 8 字节大端 size，与 server/main.go computeQuickHash 保持一致。
// 注意服务端也可能在 size==0 之外收到空切片（Go 的空字节切片哈希），
// 因此对空文件同样走整文件分支（写入 0 字节）再追加 uint64_be(0)。
func computeQuickHash(path string) (hash string, size int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	size = st.Size()
	if size < 0 {
		return "", 0, os.ErrInvalid
	}
	h := sha256.New()
	if err := hashQuickFile(f, h, size); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), size, nil
}

// computeQuickHashBytes 按同一算法对内存中的字节计算 Quick Hash（测试/小数据用）。
// 与 server/main_test.go 的 computeQuickHash 是同一个函数形状，便于用完全相同的
// 测试向量逐字节比对摘要。
func computeQuickHashBytes(data []byte) string {
	size := int64(len(data))
	h := sha256.New()
	if size <= 3*QuickHashChunkSize {
		h.Write(data)
	} else {
		mid := (size - QuickHashChunkSize) / 2
		h.Write(data[0:QuickHashChunkSize])
		h.Write(data[mid : mid+QuickHashChunkSize])
		h.Write(data[size-QuickHashChunkSize : size])
	}
	var sz [8]byte
	binary.BigEndian.PutUint64(sz[:], uint64(size))
	h.Write(sz[:])
	return hex.EncodeToString(h.Sum(nil))
}

// hashQuickFile 把文件内容按统一算法喂进哈希，并追加 uint64_be(size)。
// 参数只依赖 io.Reader/io.Seeker，便于测试在内存里喂数据（与 server/main_test.go
// 使用完全相同的确定性测试向量，验证摘要逐字节一致）。
func hashQuickFile(f io.ReadSeeker, h io.Writer, size int64) error {
	const chunk = QuickHashChunkSize
	if size <= 3*chunk {
		// 空文件时 io.Copy 直接返回，不做额外写入（等价于喂入空切片）。
		if _, err := io.Copy(h, f); err != nil {
			return err
		}
	} else {
		mid := (size - chunk) / 2
		for _, off := range []int64{0, mid, size - chunk} {
			if _, err := f.Seek(off, io.SeekStart); err != nil {
				return err
			}
			if _, err := io.CopyN(h, f, chunk); err != nil {
				return err
			}
		}
	}
	// 无论分支都追加 8 字节大端长度，与服务端 computeQuickHash 保持一致。
	var sz [8]byte
	binary.BigEndian.PutUint64(sz[:], uint64(size))
	_, err := h.Write(sz[:])
	return err
}

// normalizeFileHash 规范化 fileHash：去空白、转小写；仅接受 64 位十六进制，
// 否则返回空串（视为未上报，不参与严格校验）。与服务端 normalizeFileHash 规则一致。
func normalizeFileHash(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if len(s) != 64 {
		return ""
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return ""
		}
	}
	return s
}

// validFileHash 判断是否已是规范化后的 64 位小写十六进制。
func validFileHash(s string) bool {
	return len(s) == 64 && normalizeFileHash(s) == s
}
