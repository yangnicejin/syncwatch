package com.syncwatch.app

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test
import java.io.File
import java.io.FileOutputStream
import java.security.MessageDigest
import kotlin.random.Random

/**
 * Issue #18：片源 Quick Hash 必须与服务端 `server/main.go` 的 `computeQuickHash` 逐字节一致。
 *
 * 测试向量与 `server/main_test.go` 的 `TestComputeQuickHash` 完全一致，期望摘要由 Go 参考实现
 * 计算得到（见各断言的常量），Android 端必须产出相同的 64 位小写十六进制。
 */
class VideoQuickHashTest {

    private val chunk = VideoQuickHash.CHUNK_SIZE // 65536

    // ---- 与 server/main_test.go TestComputeQuickHash 完全相同的向量 ----

    @Test
    fun emptyFileMatchesServerReference() {
        val (hash, size) = VideoQuickHash.compute(emptyFile())
        assertEquals(0L, size)
        assertEquals("af5570f5a1810b7af78caf4bc70a660f0df51e42baf91d4de5b2328de0e83dfc", hash)
        assertEquals(64, hash.length)
        assertEquals(hash.lowercase(), hash)
    }

    @Test
    fun smallFileMatchesServerReference() {
        // 服务端向量：small := []byte("hello quick hash") → 整文件 + uint64_be(size)
        val content = "hello quick hash".toByteArray()
        assertEquals(16, content.size)
        val (hash, size) = VideoQuickHash.compute(bytesFile(content))
        assertEquals(16L, size)
        assertEquals("b0c3ebef71dd0941393eedc65eeadbe63832a75db66c02acbeccfca805c6b2f3", hash)

        // 用独立公式再验证一次：SHA-256(data + uint64_be(len))
        val md = MessageDigest.getInstance("SHA-256")
        md.update(content)
        md.update(ByteArray(8) { i -> (16L ushr (56 - i * 8)).toByte() })
        assertEquals(VideoQuickHash.hexLower(md.digest()), hash)
    }

    @Test
    fun boundary196608UsesWholeFileBranch() {
        // 服务端向量：edge := make([]byte, 3*QuickHashChunkSize) → 恰好 3×64KiB 走整文件分支。
        val (hash, size) = VideoQuickHash.compute(bytesFile(ByteArray(3 * chunk)))
        assertEquals(196608L, size)
        assertEquals("e4b2a0dcf3467299b7790913d8a28511c4f047dcf105bd77a68e9a948ae1c419", hash)
    }

    @Test
    fun oneByteOverBoundaryUsesSampledBranch() {
        // 服务端向量：big := make([]byte, 3*QuickHashChunkSize+1) → head + mid + tail + uint64_be(size)
        val (hash, size) = VideoQuickHash.compute(bytesFile(ByteArray(3 * chunk + 1)))
        assertEquals(196609L, size)
        assertEquals("84c85075b5ca4c7547ba15171e1e58db925e3fde16646b9178b0d6397cc45d26", hash)
    }

    @Test
    fun hugeFileMatchesServerReference() {
        // 服务端向量：huge := make([]byte, 5*QuickHashChunkSize)，存在真正未采样的中间区间。
        val (hash, size) = VideoQuickHash.compute(bytesFile(ByteArray(5 * chunk)))
        assertEquals(327680L, size)
        assertEquals("5e2f1c747f5eb4e4ed65b06d6d10eb116627f80d58fb9a365be636a2b66be4a4", hash)
    }

    // ---- 与服务端同样的"采样覆盖"语义 ----

    @Test
    fun midByteChangeChangesLargeFileHash() {
        val big = ByteArray(3 * chunk + 1)
        val mid = (big.size - chunk) / 2
        val big2 = big.copyOf().also { it[mid + 10] = 0xFF.toByte() }
        val h1 = VideoQuickHash.compute(bytesFile(big)).first
        val h2 = VideoQuickHash.compute(bytesFile(big2)).first
        assertTrue("mid 段差异应导致 QuickHash 不同", h1 != h2)
    }

    @Test
    fun unsampledGapDoesNotAffectHugeFileHash() {
        val huge = ByteArray(5 * chunk)
        val hugeMid = (huge.size - chunk) / 2
        // 5×64KiB 时 mid 区间之后、tail 之前存在未采样区间（与服务端测试同样断言该前提）。
        assertTrue(hugeMid + chunk < huge.size - chunk)
        val huge2 = huge.copyOf().also { it[hugeMid + chunk + 10] = 0xFF.toByte() }
        val h1 = VideoQuickHash.compute(bytesFile(huge)).first
        val h2 = VideoQuickHash.compute(bytesFile(huge2)).first
        assertEquals("未采样区域差异不应影响 QuickHash", h1, h2)
    }

    @Test
    fun distinctContentProducesDistinctHashForSmallFiles() {
        val a = VideoQuickHash.compute(bytesFile("aaa".toByteArray())).first
        val b = VideoQuickHash.compute(bytesFile("aab".toByteArray())).first
        assertFalse(a == b)
    }

    @Test
    fun deterministicOverManyRandomSizes() {
        // 用随机内容验证跨平台实现：Android 与 Go 都只依赖 SHA-256 + 8 字节大端长度，
        // 这里同时对比"整文件缓冲"参考实现（与 Go 参考实现同构），覆盖 0B ~ 5chunk+7 的各种大小。
        val rnd = Random(20240618)
        val sizes = listOf(0, 1, 7, 1024, 65535, 65536, 65537, 196607, 196608, 196609, 262144, 262145, 3 * chunk + 4096, 5 * chunk + 7)
        for (size in sizes) {
            val data = ByteArray(size).also { rnd.nextBytes(it) }
            val expected = referenceGoStyle(data)
            val (got, gotSize) = VideoQuickHash.compute(bytesFile(data))
            assertEquals("size=$size 的 QuickHash 必须与参考实现一致", expected, got)
            assertEquals(size.toLong(), gotSize)
        }
    }

    // ---- ContentResolver 路径无法在纯 JVM 单测里跑；这里直接测 channel / 顺序实现共用的公开算法 ----

    @Test
    fun normalizeFileHashMatchesServer() {
        val hex = "a".repeat(64)
        assertEquals(hex, VideoQuickHash.normalizeFileHash("  " + hex.uppercase() + " "))
        assertEquals("", VideoQuickHash.normalizeFileHash(""))
        assertEquals("", VideoQuickHash.normalizeFileHash("abc"))
        assertEquals("", VideoQuickHash.normalizeFileHash("g".repeat(64)))
        assertEquals("", VideoQuickHash.normalizeFileHash("a".repeat(63)))
        assertEquals("", VideoQuickHash.normalizeFileHash("a".repeat(65)))
    }

    // ---------- helpers ----------

    private fun emptyFile(): File = bytesFile(ByteArray(0))

    private fun bytesFile(data: ByteArray): File {
        val f = File.createTempFile("quickhash-", ".bin")
        f.deleteOnExit()
        FileOutputStream(f).use { it.write(data) }
        return f
    }

    /** 与 Go 参考实现同构的整文件缓冲版（小文件整读，大文件 head/mid/tail + uint64_be）。 */
    private fun referenceGoStyle(data: ByteArray): String {
        val size = data.size.toLong()
        val md = MessageDigest.getInstance("SHA-256")
        if (size <= 3L * chunk) {
            md.update(data)
        } else {
            val mid = ((size - chunk) / 2).toInt()
            md.update(data, 0, chunk)
            md.update(data, mid, chunk)
            md.update(data, data.size - chunk, chunk)
        }
        md.update(ByteArray(8) { i -> (size ushr (56 - i * 8)).toByte() })
        return VideoQuickHash.hexLower(md.digest())
    }
}
