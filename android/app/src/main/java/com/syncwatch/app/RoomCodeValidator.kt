package com.syncwatch.app

/**
 * Issue #17：自定义房间名校验，与服务端 server/main.go 的 normalizeRoomCode / validateRoomCode 保持一致。
 *
 * 规则：
 *  - 去掉首尾空白；
 *  - ASCII 小写 a-z 转成大写 A-Z；汉字与数字原样保留；
 *  - 长度按 Unicode 码点计 1..6；
 *  - 每个码点必须是汉字（Unicode Script = Han）或 ASCII A-Z / 0-9。
 *
 * 注意：`Character.UnicodeScript.of(cp)` 在 API 24 才加入，而 minSdk 正好是 24，可以直接使用。
 */
object RoomCodeValidator {
    const val MAX_LENGTH = 6
    const val LENGTH_RULE = "最多 6 个字符，仅支持中文、英文字母和数字"

    /** 去首尾空白，并把 ASCII a-z 转成 A-Z；其它字符原样保留（由 [isValid] 决定是否合法）。 */
    fun normalize(raw: String): String {
        val trimmed = raw.trim()
        if (trimmed.isEmpty()) return ""
        val sb = StringBuilder(trimmed.length)
        var i = 0
        while (i < trimmed.length) {
            val cp = trimmed.codePointAt(i)
            sb.appendCodePoint(if (cp in 'a'.code..'z'.code) cp - ('a'.code - 'A'.code) else cp)
            i += Character.charCount(cp)
        }
        return sb.toString()
    }

    /** 校验已规范化的房间名：1..6 个码点，每个码点为汉字或 ASCII A-Z / 0-9。 */
    fun isValid(code: String): Boolean {
        val normalized = normalize(code)
        if (normalized.isEmpty()) return false
        val count = normalized.codePointCount(0, normalized.length)
        if (count < 1 || count > MAX_LENGTH) return false
        var i = 0
        while (i < normalized.length) {
            val cp = normalized.codePointAt(i)
            if (!isAllowedCodePoint(cp)) return false
            i += Character.charCount(cp)
        }
        return true
    }

    private fun isAllowedCodePoint(cp: Int): Boolean =
        (cp in 'A'.code..'Z'.code) ||
            (cp in '0'.code..'9'.code) ||
            Character.UnicodeScript.of(cp) == Character.UnicodeScript.HAN
}
