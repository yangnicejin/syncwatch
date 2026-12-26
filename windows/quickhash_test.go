package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// quickHashOfBytes 用与服务端测试相同的独立参考实现计算期望摘要。
func quickHashOfBytes(data []byte) string {
	size := int64(len(data))
	const chunk = QuickHashChunkSize
	h := sha256.New()
	if size <= 3*chunk {
		h.Write(data)
	} else {
		mid := (size - chunk) / 2
		h.Write(data[0:chunk])
		h.Write(data[mid : mid+chunk])
		h.Write(data[size-chunk : size])
	}
	var sz [8]byte
	binary.BigEndian.PutUint64(sz[:], uint64(size))
	h.Write(sz[:])
	return hex.EncodeToString(h.Sum(nil))
}

func writeTestFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatalf("写入测试文件失败: %v", err)
	}
	return p
}

// TestComputeQuickHashFiles 用与 server/main_test.go TestComputeQuickHash 完全一致的
// 确定性测试向量（0B、小文件、196608B 边界、>196608B 大文件），断言与参考实现逐字节一致。
func TestComputeQuickHashFiles(t *testing.T) {
	// 0 字节：SHA-256(uint64_be(0))。
	empty := writeTestFile(t, "empty.bin", nil)
	if got, size, err := computeQuickHashFile(empty); err != nil || size != 0 || got != quickHashOfBytes(nil) {
		t.Fatalf("0B QuickHash = (%q, %d, %v), want (%q, 0, nil)", got, size, err, quickHashOfBytes(nil))
	}

	// 小文件（<= 3×64KiB）：整文件 + uint64_be(size) 的 SHA-256。
	smallData := []byte("hello quick hash")
	h := sha256.New()
	h.Write(smallData)
	var sz [8]byte
	binary.BigEndian.PutUint64(sz[:], uint64(len(smallData)))
	h.Write(sz[:])
	want := hex.EncodeToString(h.Sum(nil))
	small := writeTestFile(t, "small.bin", smallData)
	got, size, err := computeQuickHashFile(small)
	if err != nil || size != int64(len(smallData)) || got != want || len(got) != 64 {
		t.Fatalf("小文件 QuickHash = (%q, %d, %v), want (%q, %d, nil)（64 位小写十六进制）", got, size, err, want, len(smallData))
	}
	if strings.ToLower(got) != got {
		t.Fatal("QuickHash 应为小写十六进制")
	}
	// 与独立参考实现一致（与 server/main_test.go 的小文件向量同源）。
	if got != quickHashOfBytes(smallData) {
		t.Fatalf("小文件 QuickHash 与参考实现不一致: %q vs %q", got, quickHashOfBytes(smallData))
	}

	// 边界：恰好 3×65536 走整文件分支；多 1 字节走 3 段采样分支。
	edgeData := make([]byte, 3*QuickHashChunkSize)
	edge := writeTestFile(t, "edge.bin", edgeData)
	wantEdge := quickHashOfBytes(edgeData)
	if got, size, err := computeQuickHashFile(edge); err != nil || size != int64(len(edgeData)) || len(got) != 64 || got != wantEdge {
		t.Fatalf("边界大小 QuickHash = (%q, %d, %v), want (%q, %d, nil)", got, size, err, wantEdge, len(edgeData))
	}

	// 大文件（3×65536+1）：head + mid + tail + uint64_be(size)。
	bigData := make([]byte, 3*QuickHashChunkSize+1)
	for i := range bigData {
		bigData[i] = byte(i * 7)
	}
	big := writeTestFile(t, "big.bin", bigData)
	h2 := sha256.New()
	h2.Write(bigData[:QuickHashChunkSize])
	mid := (len(bigData) - QuickHashChunkSize) / 2
	h2.Write(bigData[mid : mid+QuickHashChunkSize])
	h2.Write(bigData[len(bigData)-QuickHashChunkSize:])
	binary.BigEndian.PutUint64(sz[:], uint64(len(bigData)))
	h2.Write(sz[:])
	wantBig := hex.EncodeToString(h2.Sum(nil))
	gotBig, sizeBig, err := computeQuickHashFile(big)
	if err != nil || sizeBig != int64(len(bigData)) || gotBig != wantBig {
		t.Fatalf("大文件 QuickHash = (%q, %d, %v), want (%q, %d, nil)", gotBig, sizeBig, err, wantBig, len(bigData))
	}
	if gotBig != quickHashOfBytes(bigData) {
		t.Fatalf("大文件 QuickHash 与参考实现不一致: %q vs %q", gotBig, quickHashOfBytes(bigData))
	}

	// 中间字节不同 → 大文件哈希不同（采样覆盖 mid）。
	big2 := append([]byte(nil), bigData...)
	big2[mid+10] ^= 0xff
	p2 := writeTestFile(t, "big2.bin", big2)
	if got, _, err := computeQuickHashFile(p2); err != nil || got == wantBig {
		t.Fatalf("mid 段差异应导致 QuickHash 不同: got=%q err=%v", got, err)
	}

	// 未采样区域（mid 之后、tail 之前的空隙）的差异不影响 QuickHash：
	// 用 5×64KiB 的文件，使其存在真正未被采样的区间。
	hugeData := make([]byte, 5*QuickHashChunkSize)
	huge := writeTestFile(t, "huge.bin", hugeData)
	hugeHash, _, err := computeQuickHashFile(huge)
	if err != nil {
		t.Fatalf("huge QuickHash 失败: %v", err)
	}
	hugeMid := (len(hugeData) - QuickHashChunkSize) / 2
	if hugeMid+QuickHashChunkSize < len(hugeData)-QuickHashChunkSize {
		huge2 := append([]byte(nil), hugeData...)
		huge2[hugeMid+QuickHashChunkSize+10] ^= 0xff
		pHuge2 := writeTestFile(t, "huge2.bin", huge2)
		if got, _, err := computeQuickHashFile(pHuge2); err != nil || got != hugeHash {
			t.Fatalf("未采样区域差异不应影响 QuickHash: got=%q want=%q err=%v", got, hugeHash, err)
		}
	} else {
		t.Fatal("测试意图：5×64KiB 文件应存在未采样区间")
	}

	// 不存在的文件 → 返回错误。
	if _, _, err := computeQuickHashFile(filepath.Join(t.TempDir(), "missing.bin")); err == nil {
		t.Fatal("不存在的文件应返回错误")
	}
}

func TestNormalizeFileHashWindows(t *testing.T) {
	want := strings.Repeat("ab", 32)
	if got := normalizeFileHash("  " + strings.ToUpper(want) + " "); got != want {
		t.Fatalf("应去空白转小写，得到 %q", got)
	}
	for _, bad := range []string{"", "abc", strings.Repeat("g", 64), strings.Repeat("a", 63), strings.Repeat("a", 65)} {
		if got := normalizeFileHash(bad); got != "" {
			t.Fatalf("非法哈希 %q 应返回空串，得到 %q", bad, got)
		}
	}
}
