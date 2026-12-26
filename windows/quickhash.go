// quickhash.go: 片源 Quick Hash（Issue #18）
//
// 与服务端 server/main.go 的 computeQuickHash 必须逐字节一致，算法见
// docs/02-同步协议.md「Quick Hash」一节：
//   - size <= 3*QuickHashChunkSize(196608)：SHA-256(整个文件 [0,size) + uint64_be(size))
//   - size >  3*QuickHashChunkSize：SHA-256(head[0,64KiB) + mid[(size-64KiB)/2,+64KiB) + tail[size-64KiB,size) + uint64_be(size))
//
// 仅采样 3×64KiB，几十毫秒内即可区分不同片源，避免整文件哈希阻塞客户端。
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

// computeQuickHashFile 计算本地文件的 Quick Hash，返回 64 位小写十六进制与文件字节大小。
// 文件内容只读一次：流式喂入 sha256，不把整个文件载入内存（>196608 只读三段各 64KiB）。
func computeQuickHashFile(path string) (hash string, size int64, err error) {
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
	const chunk = QuickHashChunkSize
	h := sha256.New()
	if size <= 3*chunk {
		if _, err := io.Copy(h, f); err != nil {
			return "", 0, err
		}
	} else {
		mid := (size - chunk) / 2
		for _, off := range []int64{0, mid, size - chunk} {
			if _, err := f.Seek(off, io.SeekStart); err != nil {
				return "", 0, err
			}
			if _, err := io.CopyN(h, f, chunk); err != nil {
				return "", 0, err
			}
		}
	}
	// 无论分支都追加 8 字节大端长度，与服务端 computeQuickHash 保持一致。
	var sz [8]byte
	binary.BigEndian.PutUint64(sz[:], uint64(size))
	h.Write(sz[:])
	return hex.EncodeToString(h.Sum(nil)), size, nil
}

// normalizeFileHash 规范化 fileHash：去空白、转小写；仅接受 64 位十六进制，
// 否则返回空串（视为未上报）。与服务端 normalizeFileHash 规则一致。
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
