//go:build windows

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Issue #18：Quick Hash 是"客户端与服务端必须逐字节一致"的算法。
// 这里照搬 server/main_test.go 的 TestComputeQuickHash 全部确定性测试向量
// （小文件 / 恰好 3×64KiB 边界 / 多 1 字节 / mid 段差异 / 5×64KiB 未采样区域），
// 既有内存版也有落盘版，确保 gui 实现与 server/main.go computeQuickHash 完全一致。

func TestComputeQuickHash(t *testing.T) {
	// ---- 与 server/main_test.go 完全相同的确定性向量 ----

	// 小文件（<= 3×64KiB）：整文件 + uint64_be(size) 的 SHA-256。
	small := []byte("hello quick hash")
	h := sha256.New()
	h.Write(small)
	var sz [8]byte
	binary.BigEndian.PutUint64(sz[:], uint64(len(small)))
	h.Write(sz[:])
	want := hex.EncodeToString(h.Sum(nil))
	if got := computeQuickHashBytes(small); got != want || len(got) != 64 {
		t.Fatalf("小文件 QuickHash = %q, want %q（64 位小写十六进制）", got, want)
	}
	if strings.ToLower(want) != want {
		t.Fatal("QuickHash 应为小写十六进制")
	}

	// 边界：恰好 3×65536 走整文件分支；多 1 字节走 3 段采样分支。
	edge := make([]byte, 3*QuickHashChunkSize)
	if got := computeQuickHashBytes(edge); len(got) != 64 {
		t.Fatalf("边界大小 QuickHash 长度错误: %d", len(got))
	}
	big := make([]byte, 3*QuickHashChunkSize+1)
	h2 := sha256.New()
	h2.Write(big[:QuickHashChunkSize])
	mid := (len(big) - QuickHashChunkSize) / 2
	h2.Write(big[mid : mid+QuickHashChunkSize])
	h2.Write(big[len(big)-QuickHashChunkSize:])
	binary.BigEndian.PutUint64(sz[:], uint64(len(big)))
	h2.Write(sz[:])
	wantBig := hex.EncodeToString(h2.Sum(nil))
	if got := computeQuickHashBytes(big); got != wantBig {
		t.Fatalf("大文件 QuickHash = %q, want %q", got, wantBig)
	}

	// 中间字节不同 → 大文件哈希不同（采样覆盖 mid）。
	big2 := append([]byte(nil), big...)
	big2[mid+10] ^= 0xff
	if computeQuickHashBytes(big2) == wantBig {
		t.Fatal("mid 段差异应导致 QuickHash 不同")
	}

	// 未采样区域（mid 之后、tail 之前的空隙）的差异不影响 QuickHash：
	// 用 5×64KiB 的文件，使其存在真正未被采样的区间。
	huge := make([]byte, 5*QuickHashChunkSize)
	hugeHash := computeQuickHashBytes(huge)
	hugeMid := (len(huge) - QuickHashChunkSize) / 2
	if hugeMid+QuickHashChunkSize < len(huge)-QuickHashChunkSize {
		huge2 := append([]byte(nil), huge...)
		huge2[hugeMid+QuickHashChunkSize+10] ^= 0xff
		if computeQuickHashBytes(huge2) != hugeHash {
			t.Fatal("未采样区域差异不应影响 QuickHash")
		}
	} else {
		t.Fatal("测试意图：5×64KiB 文件应存在未采样区间")
	}

	// ---- 以下是"服务端 computeQuickHash(字节) == 客户端 computeQuickHash(文件)"的锚点 ----

	// 空文件：整文件分支写入 0 字节 + uint64_be(0)。
	emptyWant := computeQuickHashBytes(nil)
	if len(emptyWant) != 64 || emptyWant != wantEmptyFile {
		t.Fatalf("空文件 QuickHash = %q, want %q", emptyWant, wantEmptyFile)
	}

	// 关键边界：落盘文件的摘要必须和内存向量一模一样，且返回的 size 正确。
	writeTmp := func(name string, data []byte) string {
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatalf("写临时文件失败: %v", err)
		}
		return p
	}
	vectors := []struct {
		name string
		data []byte
		want string
	}{
		{"empty", nil, wantEmptyFile},
		{"small", small, want},
		{"edge-3chunk", edge, computeQuickHashBytes(edge)},
		{"big-3chunk+1", big, wantBig},
		{"huge-5chunk", huge, hugeHash},
	}
	for _, v := range vectors {
		path := writeTmp(v.name+".bin", v.data)
		got, size, err := computeQuickHash(path)
		if err != nil {
			t.Fatalf("%s: computeQuickHash 失败: %v", v.name, err)
		}
		if size != int64(len(v.data)) {
			t.Fatalf("%s: size = %d, want %d", v.name, size, len(v.data))
		}
		if got != v.want {
			t.Fatalf("%s: 文件 QuickHash = %q, want %q", v.name, got, v.want)
		}
		if len(got) != 64 || strings.ToLower(got) != got {
			t.Fatalf("%s: 应为 64 位小写十六进制，got %q", v.name, got)
		}
	}

	// 文件版同样要满足"mid 段差异 → 哈希不同"与"未采样差异 → 哈希相同"。
	midFile := writeTmp("mid.bin", big2)
	if got, _, err := computeQuickHash(midFile); err != nil || got == wantBig {
		t.Fatalf("mid 段差异的文件 QuickHash 应不同: got=%q err=%v", got, err)
	}
	huge2 := append([]byte(nil), huge...)
	huge2[hugeMid+QuickHashChunkSize+10] ^= 0xff
	hugeFile := writeTmp("huge2.bin", huge2)
	if got, _, err := computeQuickHash(hugeFile); err != nil || got != hugeHash {
		t.Fatalf("未采样区差异的文件 QuickHash 应相同: got=%q want=%q err=%v", got, hugeHash, err)
	}

	// 文件不存在要返回错误（LoadVideo 侧据此留空哈希、不阻断播放）。
	if _, _, err := computeQuickHash(filepath.Join(t.TempDir(), "nope.bin")); err == nil {
		t.Fatal("不存在的文件应返回错误")
	}
}

// wantEmptyFile 是空文件（size=0）Quick Hash：SHA-256(uint64_be(0))，与 server 一致。
// 注意它不是 SHA-256("")（e3b0c442…b855），而是空输入 + 8 字节零长度前缀的摘要。
const wantEmptyFile = "af5570f5a1810b7af78caf4bc70a660f0df51e42baf91d4de5b2328de0e83dfc"

func TestComputeQuickHashEmptyVector(t *testing.T) {
	// 显式校验上面的常量确实是 server 算法对空切片的结果（防止常量写错）。
	h := sha256.New()
	var sz [8]byte
	h.Write(sz[:])
	if got := hex.EncodeToString(h.Sum(nil)); got != wantEmptyFile {
		t.Fatalf("空文件锚点计算错误: %q want %q", got, wantEmptyFile)
	}
	if computeQuickHashBytes(nil) != wantEmptyFile {
		t.Fatalf("computeQuickHashBytes(nil) = %q", computeQuickHashBytes(nil))
	}
	// 它不是空串的 SHA-256：脚长 8 字节必须被喂进去。
	if wantEmptyFile == "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Fatal("空文件摘要不应等于 SHA-256(\"\")")
	}
}

func TestNormalizeFileHash(t *testing.T) {
	hashA := strings.Repeat("a", 64)
	hashB := strings.Repeat("b", 64)
	if hashA == hashB {
		t.Fatal("测试前提错误")
	}
	if got := normalizeFileHash("  " + strings.ToUpper(hashA) + " "); got != hashA {
		t.Fatalf("应去空白转小写，得到 %q", got)
	}
	for _, bad := range []string{"", "abc", strings.Repeat("g", 64), strings.Repeat("a", 63), strings.Repeat("a", 65)} {
		if got := normalizeFileHash(bad); got != "" {
			t.Fatalf("非法哈希 %q 应返回空串，得到 %q", bad, got)
		}
	}
	if !validFileHash(hashA) || validFileHash(strings.ToUpper(hashA)) || validFileHash("abc") {
		t.Fatal("validFileHash 只接受规范化后的 64 位小写十六进制")
	}
}

// 同一内容、不同路径：哈希只取决于内容（路径不参与摘要）。
func TestComputeQuickHashIsContentAddressed(t *testing.T) {
	data := []byte("same content")
	dir := t.TempDir()
	p1 := filepath.Join(dir, "a.mp4")
	p2 := filepath.Join(dir, "b.mkv")
	for _, p := range []string{p1, p2} {
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h1, s1, err1 := computeQuickHash(p1)
	h2, s2, err2 := computeQuickHash(p2)
	if err1 != nil || err2 != nil || h1 != h2 || s1 != s2 || s1 != int64(len(data)) {
		t.Fatalf("同内容应同哈希: h1=%q h2=%q s1=%d s2=%d err=%v/%v", h1, h2, s1, s2, err1, err2)
	}
	// 内容不同 → 哈希不同
	if err := os.WriteFile(p2, []byte("other content"), 0o644); err != nil {
		t.Fatal(err)
	}
	h3, _, _ := computeQuickHash(p2)
	if h3 == h1 {
		t.Fatal("不同内容应得到不同哈希")
	}
	_ = bytes.Equal(data, data)
}
