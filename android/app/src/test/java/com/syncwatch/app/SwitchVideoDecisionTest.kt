package com.syncwatch.app

import org.json.JSONArray
import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * Issue #16：房内换片（switchVideo）客户端决策规则与协议字段（docs §13.5）。
 *
 * 规则：用户选好新视频后 —
 *  - 自己当前不是 "ok"（pending / mismatch）且房间已有参考且 refSwitcher 不是自己 → 只发 fileInfo 对齐；
 *  - 否则（自己 ok / 自己就是 refSwitcher / 房间还没有参考）→ 发 switchVideo。
 *
 * 注意：本地 JVM 单元测试里 android.jar 的 org.json 是桩实现（方法都抛 "not mocked"）。
 * 协议序列化/解析用例走 testImplementation 引入的真实 org.json（见 app/build.gradle），
 * 只依赖 org.json 而不触碰任何 Android 框架类。
 */
class SwitchVideoDecisionTest {

    private val ref = RoomVerifyState(
        host = "小明",
        verifyMode = "strict",
        refFile = "episode1.mp4",
        refSize = 100L,
        refDuration = 600.0,
        refHash = "a".repeat(64),
        videoEpoch = 1,
        refSwitcher = "小明"
    )

    private fun member(name: String, match: String, epoch: Int = 1): MemberInfo =
        MemberInfo(name = name, state = "paused", file = "episode1.mp4", fileMatch = match, videoEpoch = epoch)

    @Test
    fun selfMatchedOkInitiatesSwitch() {
        // 自己已是 ok（想换到下一集）→ 发 switchVideo 更新房间参考。
        val members = listOf(member("小红", "ok"), member("小明", "ok"))
        assertTrue(shouldInitiateRoomSwitch(ref, members, "小红"))
    }

    @Test
    fun pendingWithOtherSwitcherAlignsOnly() {
        // 自己 pending（别人刚换片），参考是别人建的 → 只发 fileInfo，绝不再发 switchVideo。
        val members = listOf(member("小明", "ok"), member("小红", "pending"))
        assertFalse(shouldInitiateRoomSwitch(ref, members, "小红"))
    }

    @Test
    fun mismatchWithOtherSwitcherAlignsOnly() {
        // 自己 mismatch（片源不对，想修正）且参考是别人建的 → 只发 fileInfo。
        val members = listOf(member("小明", "ok"), member("小红", "mismatch"))
        assertFalse(shouldInitiateRoomSwitch(ref, members, "小红"))
    }

    @Test
    fun selfIsRefSwitcherInitiatesSwitch() {
        // 自己就是 refSwitcher（自己换了片但还没被刷新成 ok）→ 再次选片算发起换片。
        val switched = ref.copy(videoEpoch = 2, refSwitcher = "小红", refFile = "episode2.mp4", refHash = "b".repeat(64))
        val members = listOf(member("小明", "pending", 1), member("小红", "pending", 0))
        assertTrue(shouldInitiateRoomSwitch(switched, members, "小红"))
    }

    @Test
    fun roomWithoutReferenceInitiatesSwitch() {
        // 房间还没有参考片源（新房间 / 旧服务器）→ 发 switchVideo。
        val noRef = RoomVerifyState(host = "小明", verifyMode = "strict", videoEpoch = 1, refSwitcher = "")
        val members = listOf(member("小红", "pending", 0))
        assertTrue(shouldInitiateRoomSwitch(noRef, members, "小红"))
        // 未进房时 verifyState 就是默认值（默认 refSwitcher 也可能是别人）→ 依然 true。
        assertTrue(shouldInitiateRoomSwitch(RoomVerifyState(), emptyList(), "小红"))
        assertTrue(shouldInitiateRoomSwitch(RoomVerifyState(refSwitcher = "小明"), emptyList(), "小红"))
    }

    @Test
    fun onlyFileReferenceStillCountsAsRoomReference() {
        // switchVideo 时 duration=0 的房间只有 refFile：仍算"已有参考"，pending 成员只能对齐。
        val fileOnly = RoomVerifyState(refFile = "episode2.mp4", refHash = "", refDuration = 0.0, videoEpoch = 2, refSwitcher = "小明")
        assertTrue(fileOnly.hasRoomRef())
        assertFalse(fileOnly.hasReference())
        assertFalse(shouldInitiateRoomSwitch(fileOnly, listOf(member("小红", "pending", 1)), "小红"))
    }

    @Test
    fun missingSelfRowTreatedAsPending() {
        // members 里找不到自己（刚进房 / 成员广播还没到）→ 按 pending 处理（对齐已有参考）。
        val members = listOf(member("小明", "ok"))
        assertFalse(shouldInitiateRoomSwitch(ref, members, "小红"))
    }

    @Test
    fun fileMatchComparisonIsCaseInsensitive() {
        val members = listOf(member("小红", "OK"))
        assertTrue(shouldInitiateRoomSwitch(ref, members, "小红"))
    }

    @Test
    fun switchVideoSerializesProtocolContract() {
        val json = JSONObject(Protocol.switchVideo("第02集.mp4", 1234.5, 4096L, "abcdef0123456789"))
        assertEquals("switchVideo", json.getString("type"))
        assertEquals("第02集.mp4", json.getString("file"))
        assertEquals(1234.5, json.getDouble("duration"), 0.0001)
        assertEquals(4096L, json.getLong("size"))
        assertEquals("abcdef0123456789", json.getString("fileHash"))
        // 可选字段缺省（size=0 / fileHash 空）时不出现，与服务端 omitempty 一致。
        val minimal = JSONObject(Protocol.switchVideo("ep12.mp4", 0.0))
        assertEquals("switchVideo", minimal.getString("type"))
        assertEquals("ep12.mp4", minimal.getString("file"))
        assertEquals(0.0, minimal.getDouble("duration"), 0.0001)
        assertFalse(minimal.has("size"))
        assertFalse(minimal.has("fileHash"))
    }

    @Test
    fun parseRoomVerifyStateReadsVideoEpochAndRefSwitcher() {
        val o = JSONObject(
            """{"type":"hello","host":"小明","verifyMode":"strict","refFile":"ep2.mp4","refSize":128,"refDuration":900.5,"refHash":"ffff","videoEpoch":3,"refSwitcher":"小红"}"""
        )
        val vs = Protocol.parseRoomVerifyState(o)
        assertEquals(3, vs.videoEpoch)
        assertEquals("小红", vs.refSwitcher)
        assertEquals("ep2.mp4", vs.refFile)
        assertEquals(900.5, vs.refDuration, 0.0001)
        // 旧服务器（无这两个字段）→ videoEpoch 默认 1、refSwitcher 空串。
        val legacy = Protocol.parseRoomVerifyState(JSONObject("""{"type":"hello","host":"小明"}"""))
        assertEquals(1, legacy.videoEpoch)
        assertEquals("", legacy.refSwitcher)
    }

    @Test
    fun parseMembersReadsVideoEpoch() {
        val arr = JSONArray(
            """[
                {"name":"小明","state":"paused","file":"ep1.mp4","fileMatch":"ok","videoEpoch":2,"isHost":true},
                {"name":"小红","state":"paused","file":"ep1.mp4","fileMatch":"pending"}
            ]"""
        )
        val members = Protocol.parseMembers(arr)
        assertEquals(2, members.size)
        assertEquals(2, members[0].videoEpoch)
        assertTrue(members[0].isHost)
        // 缺省 videoEpoch 为 0（尚未上报 / 旧服务器）。
        assertEquals(0, members[1].videoEpoch)
        assertEquals("pending", members[1].fileMatch)
    }
}
