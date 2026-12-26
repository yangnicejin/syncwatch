package com.syncwatch.app

import android.content.ContentResolver
import android.net.Uri
import java.io.File
import java.io.FileInputStream
import java.io.IOException
import java.io.InputStream
import java.nio.ByteBuffer
import java.nio.channels.FileChannel
import java.security.MessageDigest

/**
 * 片源 Quick Hash（Issue #18）。
 *
 * 算法必须与服务端 `server/main.go` 的 `computeQuickHash` 逐字节一致（详见 docs/02-同步协议.md §11.1）：
 *   - `size <= 3 * 65536`（196608 字节）：SHA-256(整个文件 [0,size) + uint64_be(size))；
 *   - `size >  3 * 65536`：SHA-256(head[0,65536) + mid[(size-65536)/2, +65536) + tail[size-65536,size) + uint64_be(size))；
 *   - 无条件追加 8 字节大端 `uint64_be(size)`，输出 64 位小写十六进制。
 */
object VideoQuickHash {
    /** 采样块大小 64 KiB，与服务端 `QuickHashChunkSize` 一致。 */
    const val CHUNK_SIZE: Int = 65536

    /** 整文件分支的字节上限：3 × 64 KiB。 */
    const val FULL_READ_LIMIT: Long = 3L * CHUNK_SIZE

    /** 可随机读的 channel 上限（文件描述符/分区）：超过时走顺序采样，与可随机读路径结果相同。 */
    private const val MAX_CHANNEL_SIZE: Long = 1L shl 40

    /** 顺序回退时，已知大小超过该值就不缓冲整个文件（未知大小时才会读到底再按位置切分）。 */
    private const val MAX_BUFFERED_SEQUENTIAL: Long = 16L * 1024 * 1024

    /**
     * 计算本地文件的 Quick Hash（≤196608B 整文件读入；>196608B 随机读 head/mid/tail）。
     * @return (hashHex, actualSize)
     */
    fun compute(file: File): Pair<String, Long> {
        val size = file.length()
        FileInputStream(file).use { input ->
            val channel = input.channel
            if (size in 0L..MAX_CHANNEL_SIZE) {
                return computeForSeekableChannel(channel, size)
            }
        }
        // 超大文件：退回顺序采样。
        file.inputStream().use { stream ->
            return computeSequential(stream, size)
        }
    }

    /**
     * 计算 ContentResolver 片源的 Quick Hash。
     *
     * 优先 `openFileDescriptor(uri, "r")` → FileChannel 随机读 head/mid/tail（只读 ≤196608 字节）；
     * 若 provider 大小未知/非 seekable/定位失败，退回顺序 `openInputStream` 采样。
     *
     * @param fallbackSize 查询到的文件大小（查询不到传 -1）；仅用于顺序回退时计算 mid 位置。
     * @return (hashHex, actualSize)；读取失败时抛出异常，由调用方兜底为空哈希。
     */
    fun compute(
        contentResolver: ContentResolver,
        uri: Uri,
        fallbackSize: Long = -1L
    ): Pair<String, Long> {
        val pfd = try {
            contentResolver.openFileDescriptor(uri, "r")
        } catch (_: Exception) {
            null
        }
        if (pfd != null) {
            try {
                FileInputStream(pfd.fileDescriptor).use { input ->
                    val channel = input.channel
                    val channelSize = try {
                        if (channel.isOpen) channel.size() else -1L
                    } catch (_: Exception) {
                        -1L
                    }
                    if (channelSize in 1L..MAX_CHANNEL_SIZE) {
                        return computeForSeekableChannel(channel, channelSize)
                    }
                    // channel.size() 不可信（<=0）时，用查询到的大小再试随机读；
                    // 读不满（实际文件更短）会抛异常并落到顺序回退。
                    if (fallbackSize in 1L..MAX_CHANNEL_SIZE) {
                        return computeForSeekableChannel(channel, fallbackSize)
                    }
                }
            } catch (_: Exception) {
                // 非 seekable（position() 抛异常）或读失败：走下面的顺序回退。
            } finally {
                runCatching { pfd.close() }
            }
        }
        val stream = contentResolver.openInputStream(uri) ?: throw IOException("cannot open $uri")
        stream.use { return computeSequential(it, fallbackSize) }
    }

    // ---------- 可随机读的 channel ----------

    private fun computeForSeekableChannel(channel: FileChannel, size: Long): Pair<String, Long> {
        val digest = MessageDigest.getInstance("SHA-256")
        val buf = ByteArray(CHUNK_SIZE)
        if (size <= FULL_READ_LIMIT) {
            // 小文件：整个 [0, size) 顺序喂入。
            channel.position(0L)
            var remaining = size
            while (remaining > 0L) {
                val n = channel.read(ByteBuffer.wrap(buf, 0, minOf(remaining, CHUNK_SIZE.toLong()).toInt()))
                if (n <= 0) throw IOException("unexpected EOF at ${size - remaining}")
                digest.update(buf, 0, n)
                remaining -= n
            }
        } else {
            // 大文件：head / mid / tail 各 64 KiB（与 server computeQuickHash 同序）。
            val mid = (size - CHUNK_SIZE) / 2
            feedRange(channel, digest, buf, 0L)
            feedRange(channel, digest, buf, mid)
            feedRange(channel, digest, buf, size - CHUNK_SIZE)
        }
        appendSize(digest, size)
        return hexLower(digest.digest()) to size
    }

    /** 从 [start] 起读满 64 KiB 喂入摘要；读不满直接抛出（宁可不报哈希，也不报错哈希）。 */
    private fun feedRange(channel: FileChannel, digest: MessageDigest, buf: ByteArray, start: Long) {
        channel.position(start)
        var remaining = CHUNK_SIZE
        while (remaining > 0) {
            val n = channel.read(ByteBuffer.wrap(buf, CHUNK_SIZE - remaining, remaining))
            if (n <= 0) throw IOException("unexpected EOF at ${start + (CHUNK_SIZE - remaining)}")
            digest.update(buf, CHUNK_SIZE - remaining, n)
            remaining -= n
        }
    }

    // ---------- 顺序回退（非 seekable / 大小未知的 provider） ----------

    /**
     * 顺序读流：
     *   - 大小未知或 ≤ [MAX_BUFFERED_SEQUENTIAL]：读到底得到真实大小；≤196608 时整文件已缓冲，
     *     直接摘要；>196608 时从缓冲中按位置切 head/mid/tail；
     *   - 已知大小 > [MAX_BUFFERED_SEQUENTIAL]：边读边在 head/mid/tail 窗口落盘到 3 个小缓冲。
     */
    private fun computeSequential(stream: InputStream, fallbackSize: Long): Pair<String, Long> {
        if (fallbackSize > MAX_BUFFERED_SEQUENTIAL) {
            return computeSequentialKnownLarge(stream, fallbackSize)
        }
        val chunks = ArrayList<ByteArray>()
        var total = 0L
        val scratch = ByteArray(CHUNK_SIZE)
        while (true) {
            val n = stream.read(scratch, 0, scratch.size)
            if (n <= 0) break
            chunks.add(scratch.copyOf(n))
            total += n
            if (total > MAX_BUFFERED_SEQUENTIAL) {
                // 超出缓冲预算（大小未知的巨大流）：退回已知大小不可用的"全量缓冲"已不现实，
                // 但继续读到底仍需要保存全部字节；这里改为内存外不可行，直接抛出让上层兜底。
                throw IOException("stream too large to sample without seek: $total bytes")
            }
        }
        val whole = ByteArray(total.toInt())
        var off = 0
        for (c in chunks) {
            System.arraycopy(c, 0, whole, off, c.size)
            off += c.size
        }
        val digest = MessageDigest.getInstance("SHA-256")
        if (total <= FULL_READ_LIMIT) {
            digest.update(whole)
        } else {
            val s = total.toInt()
            val mid = (s - CHUNK_SIZE) / 2
            digest.update(whole, 0, CHUNK_SIZE)
            digest.update(whole, mid, CHUNK_SIZE)
            digest.update(whole, s - CHUNK_SIZE, CHUNK_SIZE)
        }
        appendSize(digest, total)
        return hexLower(digest.digest()) to total
    }

    /** 已知总大小（> 缓冲预算）：顺序读，把 head / mid / tail 三个 64 KiB 窗口落到小缓冲。 */
    private fun computeSequentialKnownLarge(stream: InputStream, size: Long): Pair<String, Long> {
        val midStart = (size - CHUNK_SIZE) / 2
        val tailStart = size - CHUNK_SIZE
        val head = ByteArray(CHUNK_SIZE)
        val mid = ByteArray(CHUNK_SIZE)
        val tail = ByteArray(CHUNK_SIZE)
        val scratch = ByteArray(CHUNK_SIZE)
        var pos = 0L
        while (pos < size) {
            val want = minOf(CHUNK_SIZE.toLong(), size - pos).toInt()
            val n = readUpTo(stream, scratch, want)
            if (n <= 0) break
            copyOverlap(scratch, pos, n, head, 0L)
            copyOverlap(scratch, pos, n, mid, midStart)
            copyOverlap(scratch, pos, n, tail, tailStart)
            pos += n
        }
        if (pos < size) throw IOException("unexpected EOF at $pos of $size")
        val digest = MessageDigest.getInstance("SHA-256")
        digest.update(head)
        digest.update(mid)
        digest.update(tail)
        appendSize(digest, size)
        return hexLower(digest.digest()) to size
    }

    private fun readUpTo(stream: InputStream, buf: ByteArray, max: Int): Int {
        var off = 0
        while (off < max) {
            val n = stream.read(buf, off, max - off)
            if (n <= 0) break
            off += n
        }
        return off
    }

    /** 把位于 [basePos, basePos+len) 的 [src] 片段复制到 [dest] 的 [destFrom, destFrom+dest.size) 重叠部分。 */
    private fun copyOverlap(src: ByteArray, basePos: Long, len: Int, dest: ByteArray, destFrom: Long) {
        val srcStart = maxOf(basePos, destFrom)
        val srcEnd = minOf(basePos + len, destFrom + dest.size)
        if (srcStart < srcEnd) {
            System.arraycopy(src, (srcStart - basePos).toInt(), dest, (srcStart - destFrom).toInt(), (srcEnd - srcStart).toInt())
        }
    }

    /** 追加 8 字节无符号大端 uint64_be(size)，与服务端 `binary.BigEndian.PutUint64` 一致。 */
    fun appendSize(digest: MessageDigest, size: Long) {
        digest.update(ByteArray(8) { i -> (size ushr (56 - i * 8)).toByte() })
    }

    /** 64 位小写十六进制（与 Go `hex.EncodeToString` 一致）。 */
    fun hexLower(bytes: ByteArray): String {
        val digits = "0123456789abcdef"
        val out = CharArray(bytes.size * 2)
        for (i in bytes.indices) {
            val v = bytes[i].toInt() and 0xFF
            out[i * 2] = digits[v ushr 4]
            out[i * 2 + 1] = digits[v and 0x0F]
        }
        return String(out)
    }

    /**
     * 规范化客户端上报的 fileHash：去空白、转小写；仅接受 64 位十六进制，否则返回空串。
     * 与服务端 `normalizeFileHash` 一致。
     */
    fun normalizeFileHash(raw: String): String {
        val s = raw.trim().lowercase()
        if (s.length != 64) return ""
        for (c in s) {
            if (!(c in '0'..'9' || c in 'a'..'f')) return ""
        }
        return s
    }
}
