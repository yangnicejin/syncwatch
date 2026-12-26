package com.syncwatch.app

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * Issue #17：自定义房间名（<= 6 个字符，支持中文/英文/数字）规范化与校验。
 * 规则与服务端 server/main.go 的 normalizeRoomCode / validateRoomCode 保持一致。
 */
class RoomCodeValidatorTest {

    @Test
    fun normalizeTrimsAndUppercasesAsciiKeepingHanAndDigits() {
        assertEquals("周末看片", RoomCodeValidator.normalize("  周末看片  "))
        assertEquals("一起看A1", RoomCodeValidator.normalize(" 一起看a1 "))
        assertEquals("ROOM01", RoomCodeValidator.normalize("Room01"))
        assertEquals("", RoomCodeValidator.normalize("   "))
    }

    @Test
    fun acceptsChineseEnglishAndDigits() {
        assertTrue(RoomCodeValidator.isValid("周末看片"))
        assertTrue(RoomCodeValidator.isValid("ROOM01"))
        assertTrue(RoomCodeValidator.isValid("一起看a1"))
        assertTrue(RoomCodeValidator.isValid("a"))
        assertTrue(RoomCodeValidator.isValid("123456"))
        assertTrue(RoomCodeValidator.isValid("  room1  "))
    }

    @Test
    fun rejectsEmptyAndTooLong() {
        assertFalse(RoomCodeValidator.isValid(""))
        assertFalse(RoomCodeValidator.isValid("   "))
        assertFalse(RoomCodeValidator.isValid("1234567"))
        assertFalse(RoomCodeValidator.isValid("周末看片啦啦啦"))
        assertFalse(RoomCodeValidator.isValid("abcdefg"))
    }

    @Test
    fun rejectsPunctuationSpaceAndEmoji() {
        assertFalse(RoomCodeValidator.isValid("room-1"))
        assertFalse(RoomCodeValidator.isValid("ab cd"))
        assertFalse(RoomCodeValidator.isValid("房间!"))
        assertFalse(RoomCodeValidator.isValid("ab_cd"))
        assertFalse(RoomCodeValidator.isValid("看片🎬"))
        assertFalse(RoomCodeValidator.isValid("🎬"))
        assertFalse(RoomCodeValidator.isValid("a．b"))
        assertFalse(RoomCodeValidator.isValid("ＡＢＣ"))
    }

    @Test
    fun countsCodePointsNotUtf16Units() {
        // 4 个汉字 + 2 个 ASCII = 6 个码点，合法；再加一个就超长
        assertTrue(RoomCodeValidator.isValid("周末看片ab"))
        assertFalse(RoomCodeValidator.isValid("周末看片abc"))
    }
}
