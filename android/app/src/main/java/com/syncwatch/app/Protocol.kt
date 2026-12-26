package com.syncwatch.app

import org.json.JSONArray
import org.json.JSONObject

// 与服务端一致的协议消息
data class MemberInfo(
    val name: String,
    val state: String, // playing/paused/buffering
    val file: String = "",
    val duration: Double = 0.0,
    val size: Long = 0L,
    val fileHash: String = "",
    val fileMatch: String = "", // ok / mismatch / pending（服务端实时计算）
    val isHost: Boolean = false,
    // Issue #16：该成员最近一次对齐（fileInfo / switchVideo）的房间片源世代。
    // 0 表示尚未上报；落后于房间 videoEpoch 时 fileMatch 为 "pending"（待选新片）。
    val videoEpoch: Int = 0
)

/**
 * Issue #18：房间级片源校验状态，随 hello / members 下发。
 *  - host：当前房主昵称（只有房主能发送 roomConfig）
 *  - verifyMode："strict"（默认，哈希比对）/ "lenient"（仅时长相仿 ±2s）
 *  - refFile / refSize / refDuration / refHash：房间参考片源
 * Issue #16（房内换片）：
 *  - videoEpoch：房间片源世代（新房间为 1，每次 switchVideo 递增）
 *  - refSwitcher：最近一次设置 / 切换参考片源的成员昵称
 */
data class RoomVerifyState(
    val host: String = "",
    val verifyMode: String = "strict",
    val refFile: String = "",
    val refSize: Long = 0L,
    val refDuration: Double = 0.0,
    val refHash: String = "",
    val videoEpoch: Int = 1,
    val refSwitcher: String = ""
) {
    /** 房间是否已有参考片源（refHash 非空或 refDuration > 0）。 */
    fun hasReference(): Boolean = refHash.isNotEmpty() || refDuration > 0.0

    /**
     * 房间是否已建立参考片源（与服务端 roomHasRef 同口径：refHash / refDuration / refFile 任一非空）。
     * Issue #16：switchVideo 时 duration=0 的房间只有 refFile，此时仍算"已有参考"，
     * 决策规则才会把 pending 成员判成"对齐"而不是"发起换片"。
     */
    fun hasRoomRef(): Boolean = refHash.isNotEmpty() || refDuration > 0.0 || refFile.isNotBlank()

    /** 与服务端 refReadyForPlay 相同的可校验条件：有参考且（有哈希或有时长）。 */
    fun readyForPlay(): Boolean = hasReference()

    fun verifyModeLabel(): String = when (verifyMode) {
        "lenient" -> "仅校验时长"
        else -> "严格校验"
    }
}

/**
 * Issue #16 房内换片（docs §13.5）客户端决策规则：用户选好新视频后，是发 switchVideo
 * （自己成为房间新参考、videoEpoch++、房间重置 paused@0、通知其他人重选），还是只发
 * fileInfo（对齐房间已有参考，不打扰其他人）。
 *
 * - 自己当前**不是** "ok"（pending / mismatch）且房间已有参考且 refSwitcher 不是自己
 *   → false：只发 fileInfo 对齐已有参考；再发 switchVideo 会把 videoEpoch 再次递增、把别人打成 pending；
 * - 否则（自己是 "ok"，或自己就是 refSwitcher，或房间还没有参考片源）
 *   → true：发 switchVideo；
 * - 未进房（verifyState 仍为默认值，房间没有参考）时返回 true；调用方不在房间时本来就不会发任何协议消息。
 */
fun shouldInitiateRoomSwitch(
    verifyState: RoomVerifyState,
    members: List<MemberInfo>,
    myName: String
): Boolean {
    val me = myName.trim()
    if (!verifyState.hasRoomRef()) return true
    if (me.isNotEmpty() && verifyState.refSwitcher.trim() == me) return true
    val self = members.firstOrNull { it.name.trim() == me }
    val selfMatch = self?.fileMatch?.trim()?.lowercase().orEmpty()
    // 找不到自己那一行按 "pending" 处理（与服务端 computeFileMatchLocked 的未知成员口径一致）。
    return selfMatch == "ok"
}

object Protocol {
    /**
     * Issue #17：join 增加可选 action（"create" / "join" / null=自动重连）。
     * 房间名走 RoomCodeValidator.normalize（trim + ASCII a-z -> A-Z，保留汉字与数字），
     * 不再用 String.uppercase()（会把全角/非 ASCII 字符也改写）。
     * Issue #18：join 可选携带 verifyMode（仅建房时生效，缺省由服务端按 strict 处理）。
     */
    fun join(room: String?, name: String, password: String, action: String? = null, verifyMode: String? = null): String =
        JSONObject().apply {
            put("type", "join")
            val normalizedRoom = if (room.isNullOrBlank()) "" else RoomCodeValidator.normalize(room)
            if (normalizedRoom.isNotEmpty()) put("room", normalizedRoom)
            put("name", name.trim())
            put("password", password)
            if (!action.isNullOrBlank()) put("action", action)
            if (!verifyMode.isNullOrBlank()) put("verifyMode", verifyMode)
        }.toString()

    fun play(pos: Double, rate: Float) = JSONObject().apply {
        put("type", "play"); put("position", pos); put("rate", rate.toDouble())
    }.toString()

    fun pause(pos: Double) = JSONObject().apply {
        put("type", "pause"); put("position", pos)
    }.toString()

    fun seek(pos: Double) = JSONObject().apply {
        put("type", "seek"); put("position", pos)
    }.toString()

    fun heartbeat(pos: Double, rate: Float) = JSONObject().apply {
        put("type", "heartbeat"); put("position", pos); put("rate", rate.toDouble())
    }.toString()

    fun memberState(state: String) = JSONObject().apply {
        put("type", "memberState"); put("state", state)
    }.toString()

    /**
     * Issue #18：fileInfo 携带 size（>0 时）与 fileHash（非空时）。
     * fileHash 为 Quick Hash（64 位小写十六进制），用于严格校验。
     */
    fun fileInfo(file: String, duration: Double, size: Long = 0L, fileHash: String = "") = JSONObject().apply {
        put("type", "fileInfo")
        put("file", file)
        put("duration", duration)
        if (size > 0L) put("size", size)
        if (fileHash.isNotEmpty()) put("fileHash", fileHash)
    }.toString()

    /**
     * Issue #16：房内换片。任一在线成员可发送，不离开房间、不断开语音：
     * 服务端据此 videoEpoch++、把房间参考换成发起者的新片源（refSwitcher=发起者）、
     * 房间重置为 paused @ 0，并向其他在线成员广播 sync{reason:"switchVideo"} + members。
     * duration 尚未读出时传 0（服务端只要求 file / 合法 fileHash / duration>0 三者之一），
     * 之后由调用方在播放器 READY 后补发 fileInfo 更新 refDuration（docs §13.3）。
     */
    fun switchVideo(file: String, duration: Double, size: Long = 0L, fileHash: String = "") = JSONObject().apply {
        put("type", "switchVideo")
        put("file", file)
        put("duration", duration)
        if (size > 0L) put("size", size)
        if (fileHash.isNotEmpty()) put("fileHash", fileHash)
    }.toString()

    /** Issue #18：仅房主可发送，修改房间校验模式（strict / lenient）。 */
    fun roomConfig(verifyMode: String) = JSONObject().apply {
        put("type", "roomConfig")
        put("verifyMode", verifyMode)
    }.toString()

    fun leave() = JSONObject().apply { put("type", "leave") }.toString()

    fun parseMembers(arr: JSONArray?): List<MemberInfo> {
        val list = mutableListOf<MemberInfo>()
        arr ?: return list
        for (i in 0 until arr.length()) {
            val o = arr.getJSONObject(i)
            list.add(MemberInfo(
                o.optString("name"),
                o.optString("state", "paused"),
                o.optString("file", ""),
                o.optDouble("duration", 0.0),
                o.optLong("size", 0L),
                o.optString("fileHash", ""),
                o.optString("fileMatch", ""),
                o.optBoolean("isHost", false),
                o.optInt("videoEpoch", 0)
            ))
        }
        return list
    }

    /** Issue #18：解析 hello / members 携带的房主、校验模式与参考片源。 */
    fun parseRoomVerifyState(o: JSONObject): RoomVerifyState = RoomVerifyState(
        host = o.optString("host", ""),
        verifyMode = o.optString("verifyMode", "strict").ifBlank { "strict" },
        refFile = o.optString("refFile", ""),
        refSize = o.optLong("refSize", 0L),
        refDuration = o.optDouble("refDuration", 0.0),
        refHash = o.optString("refHash", ""),
        // Issue #16：旧服务器不下发时按 1 / 空串处理（新房间初始世代为 1）。
        videoEpoch = o.optInt("videoEpoch", 1),
        refSwitcher = o.optString("refSwitcher", "")
    )
}
