package com.syncwatch.app

import android.os.Handler
import android.os.Looper
import android.util.Log
import okhttp3.*
import okio.ByteString
import org.json.JSONObject
import java.util.concurrent.TimeUnit
import java.util.Locale
import java.util.concurrent.atomic.AtomicBoolean
import kotlin.math.abs

/** Issue #16：最近一次 fileInfo / switchVideo 上报快照（供播放器 READY 后补报 duration）。 */
data class FileInfoSnapshot(
    val name: String,
    val duration: Double,
    val size: Long,
    val fileHash: String,
    val pending: Boolean
)

/**
 * 同步引擎：WebSocket 信令 <-> ExoPlayer 桥接
 */
class SyncEngine(
    private val server: String,          // host:port
    private val playerName: String,
    private val player: PlayerAdapter,
    private val listener: Listener,
    private val diagnostics: DiagnosticLog
) {
    interface PlayerAdapter {
        fun play(posSec: Double, rate: Float)      // 应用远端 play
        fun pause(posSec: Double)                  // 应用远端 pause
        fun seekTo(posSec: Double)                 // 应用远端 seek
        fun currentPos(): Double
        fun currentRate(): Float
        fun isPlaying(): Boolean
        fun isBuffering(): Boolean
        fun durationSec(): Double
    }

    interface Listener {
        // created=true 表示本次新建了房间（输入的房间码不存在时也会新建）
        fun onConnected(room: String, created: Boolean)
        fun onJoinError(msg: String)
        fun onMembers(members: List<MemberInfo>)
        fun onNotice(text: String)     // 操作归因/系统提示
        fun onDisconnected()

        // 下面是纯 UI 状态通知：不改变协议，也不改变任何同步判定。
        fun onReconnecting(attempt: Int) {}
        fun onRemoteSeek(position: Double) {}

        // hello 同时带 voiceUrl 与 voiceToken 时才回调；用于 fork 的语音扩展。
        fun onVoiceConfig(voiceUrl: String, voiceToken: String) {}

        // ---- Issue #18 片源一致性 ----
        /** hello / members 携带房主、校验模式、参考片源与成员一致性时回调。 */
        fun onVerifyStateChanged(state: RoomVerifyState, members: List<MemberInfo>) {}
        /** 本地播放或跟随远端播放被片源校验拦截时回调（reason 面向用户）。 */
        fun onFileMismatchBlocked(reason: String) {}

        // ---- Issue #16 房内换片 ----
        /**
         * 其他成员发起了 switchVideo：房间已重置为 paused @ 0，本机播放器已由 SyncEngine
         * 暂停并跳到 0。operator=发起者昵称，file=新参考文件名，videoEpoch=新片源世代。
         * 连接与语音不断开，由用户重新选片后发 fileInfo 对齐。
         */
        fun onRemoteVideoSwitched(operator: String, file: String, videoEpoch: Int) {}
    }

    companion object {
        private const val TAG = "SyncEngine"
        private const val HB_INTERVAL = 5000L
        private const val RECONNECT_DELAY = 5000L
        private const val RECONNECT_MAX = 30
        private const val SOFT_DRIFT = 0.3
    }

    private val client = OkHttpClient.Builder()
        .pingInterval(20, TimeUnit.SECONDS)
        .connectTimeout(10, TimeUnit.SECONDS)
        .readTimeout(0, TimeUnit.MILLISECONDS)
        .build()

    private var ws: WebSocket? = null
    private val main = Handler(Looper.getMainLooper())
    private val helloReceived = AtomicBoolean(false)

    // 服务器最近一次告知的房间状态（playing/paused）。
    // 本地事件与之一致 → 说明是"应用远端状态"引起的回声或播放器初始化事件，不予上报，
    // 否则加入一个正在播放的房间会把全房间拉回 0 秒（Windows 端同一处修复）。
    @Volatile private var roomState: String = "paused"
    private var roomCode = ""
    private var password = ""
    private var reconnectAttempts = 0
    private var closed = false
    private var heartbeatCount = 0

    // 切后台时暂停应用远端状态与位置心跳，避免本地暂停被广播。
    @Volatile private var syncSuspended = false
    @Volatile private var awaitingResumeChoice = false

    // 最近一次服务器快照。后台期间只缓存、不应用，回前台后据此自动对齐。
    // position 已是服务端快照时刻的进度，所以只叠加“收到快照后经过的时间”；
    // 不拿设备时钟去减服务端的 anchorMs，避免两端时钟有偏差时算错位置。
    private var snapshotState: String = "paused"
    private var snapshotPosition: Double = 0.0
    private var snapshotAtMs: Long = 0L
    private var snapshotRate: Float = 1f
    // 播放器尚未就绪（拿不到时长）时记下待对齐，READY 后再补一次。
    private var alignPending = false
    // 已对齐但未起播（房间在播、本机暂停）。此时心跳上报房间推算位置，
    // 否则停在原地的旧位置会被服务端判成漂移，触发 forceSeek 把画面自己往前跳。
    private var pendingStart = false

    // 本地操作抑制窗口（应用远端指令时不回发）
    @Volatile private var suppressUntil = 0L
    // 上次上报过的成员状态，避免每 5 秒重复发
    private var lastSentMemberState = ""
    private fun suppress(ms: Long) { suppressUntil = System.currentTimeMillis() + ms }
    private fun suppressed() = System.currentTimeMillis() < suppressUntil

    // ---- Issue #18：最近一次上报的片源信息（重连后 replay 完整 fileInfo，服务端据此恢复参考/一致性） ----
    private var lastFileName = ""
    private var lastFileSize = 0L
    private var lastFileDuration = 0.0
    private var lastFileHash = ""
    private var fileInfoPending = false

    // 最近一次 hello / members 下发的房间级片源校验状态与成员列表。
    @Volatile private var verifyState = RoomVerifyState()
    @Volatile private var latestMembers: List<MemberInfo> = emptyList()

    private val hb = object : Runnable {
        override fun run() {
            if (closed) return
            if (syncSuspended) {
                main.postDelayed(this, HB_INTERVAL)
                return
            }
            // 对齐后尚未起播、或等用户选择期间，本机停在切出位置；上报“房间此刻应在的位置”，
            // 避免停在原地被判成漂移、进而被 forceSeek 推着走。
            val reportPos = if (pendingStart || awaitingResumeChoice) currentSnapshotPos() else player.currentPos()
            send(Protocol.heartbeat(reportPos, player.currentRate()))
            val st = when {
                player.isBuffering() -> "buffering"
                player.isPlaying() -> "playing"
                else -> "paused"
            }
            if (st != lastSentMemberState) {
                lastSentMemberState = st
                send(Protocol.memberState(st))
            }
            main.postDelayed(this, HB_INTERVAL)
        }
    }

    /**
     * 建立连接并发送初始 join。
     * @param action "create" / "join"；null 表示自动重连或旧语义（服务端按"不存在则新建"处理）。
     */
    fun connect(room: String?, pass: String, action: String? = null) {
        password = pass
        if (!room.isNullOrBlank()) roomCode = room
        val normalizedAction = action?.takeIf { it.isNotBlank() }
        val url = "ws://$server/ws"
        Log.i(TAG, "connect $url room=$room action=${normalizedAction ?: "-"}")
        diagnostics.event("signaling", "connect url=$url room=${room ?: "new"} action=${normalizedAction ?: "-"}")
        val req = Request.Builder().url(url).build()
        ws = client.newWebSocket(req, object : WebSocketListener() {
            override fun onOpen(webSocket: WebSocket, response: Response) {
                diagnostics.event("signaling", "ws open")
                // Issue #17：只有初始连接带显式 action；自动重连（hello 成功后断开）必须省略 action，
                // 否则服务端会对 create 返回"房间已存在"、对 join 也可能撞上竞态。
                webSocket.send(Protocol.join(room, playerName, password, normalizedAction))
                diagnostics.event(
                    "send",
                    "join room=${room.orEmpty()} name=$playerName password=*** action=${normalizedAction ?: "-"}"
                )
            }

            override fun onMessage(webSocket: WebSocket, text: String) {
                main.post { handleMessage(text) }
            }

            override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                Log.w(TAG, "ws failure: ${t.message}")
                diagnostics.event("signaling", "ws failure: ${t.message ?: "unknown"}")
                handleDisconnect()
            }

            override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                diagnostics.event("signaling", "ws closed code=$code reason=$reason")
                handleDisconnect()
            }
        })
    }

    private fun handleDisconnect() {
        if (closed) return
        main.post {
            helloReceived.set(false)
            listener.onDisconnected()
            if (reconnectAttempts < RECONNECT_MAX) {
                reconnectAttempts++
                listener.onReconnecting(reconnectAttempts)
                listener.onNotice("连接断开，第 $reconnectAttempts 次重连…")
                main.postDelayed({
                    // 自动重连：省略 action（null），沿用服务端"不存在则新建"的兼容语义。
                    if (!closed) connect(roomCode.ifBlank { null }, password, null)
                }, RECONNECT_DELAY)
            }
        }
    }

    private fun handleMessage(text: String) {
        val m = try { JSONObject(text) } catch (e: Exception) { return }
        when (m.optString("type")) {
            "hello" -> {
                Log.i(TAG, "recv hello room=${m.optString("room")} state=${m.optString("state")} pos=${m.optDouble("position")}")
                diagnostics.event(
                    "signaling",
                    "recv hello room=${m.optString("room")} " +
                        "created=${m.optBoolean("created", false)} " +
                        "state=${m.optString("state")} pos=${m.optDouble("position")} " +
                        "voiceUrl=${m.optString("voiceUrl").ifBlank { "-" }} " +
                        "voiceTokenLen=${m.optString("voiceToken").length}"
                )
                reconnectAttempts = 0
                roomCode = m.optString("room")
                helloReceived.set(true)
                val state = m.optString("state", "paused")
                val pos = m.optDouble("position", 0.0)
                val rate = m.optDouble("rate", 1.0).toFloat()
                // 服务端 omitempty 会省掉值为 0 的 position，客户端读到的是 NaN。
                rememberSnapshot(state, sanitizeSnapshotPos(pos), rate)
                if (!syncSuspended && !awaitingResumeChoice) {
                    val target = currentSnapshotPos()
                    if (applySnapshot(state, target)) {
                        // 入房不自动起播，先告诉用户当前对齐到了哪里。
                        listener.onNotice("已对齐到房间进度 ${fmt(target)}，按播放开始")
                    }
                } else if (awaitingResumeChoice) {
                    roomState = state
                    pendingStart = state == "playing"
                }
                val voiceUrl = m.optString("voiceUrl")
                val voiceToken = m.optString("voiceToken")
                if (voiceUrl.isNotBlank() && voiceToken.isNotBlank()) {
                    listener.onVoiceConfig(voiceUrl, voiceToken)
                }
                listener.onConnected(roomCode, m.optBoolean("created", false))
                val members = Protocol.parseMembers(m.optJSONArray("members"))
                val vs = Protocol.parseRoomVerifyState(m)
                verifyState = vs
                latestMembers = members
                listener.onMembers(members)
                listener.onVerifyStateChanged(vs, members)
                // Issue #18：重连后 replay 最近一次 fileInfo（含 size / fileHash），
                // 否则服务端丢掉本机哈希，严格校验会把本机判成不一致。
                replayFileInfoIfPending()
            }
            "sync" -> {
                Log.i(TAG, "recv sync state=${m.optString("state")} pos=${m.optDouble("position")} op=${m.optString("operator")} local=$roomState")
                diagnostics.event(
                    "signaling",
                    "recv sync state=${m.optString("state")} " +
                        "pos=${m.optDouble("position")} " +
                        "op=${m.optString("operator")} local=$roomState"
                )
                val operator = m.optString("operator")
                val state = m.optString("state")
                val rate = m.optDouble("rate", 1.0).toFloat()
                var pos = m.optDouble("position", 0.0)
                val reason = m.optString("reason")
                if (syncSuspended) {
                    rememberSnapshot(state, sanitizeSnapshotPos(pos), rate)
                    roomState = state
                    return
                }
                // Issue #16 房内换片：其他成员 switchVideo 的广播（sync{state:"paused", position:0,
                // reason:"switchVideo", operator, file, videoEpoch}）。只是"被通知"：
                //   - 取消待选的"复位/跟随"，房间状态按服务端为准置为 paused @ snap 0；
                //   - 本地播放器回到 0 秒并暂停（位置防护在此不适用：换片就是要回片头）；
                //   - 通知 UI 提示"X 切换了新视频「file」，请选择对应本地视频"；
                //   - 绝不断开 WebSocket / 语音，也不改参考（参考由随后的 members 下发）。
                if (reason == "switchVideo") {
                    val switchedFile = m.optString("file")
                    val switchedEpoch = m.optInt("videoEpoch", 0).let { if (it > 0) it else verifyState.videoEpoch }
                    awaitingResumeChoice = false
                    alignPending = false
                    pendingStart = false
                    roomState = "paused"
                    rememberSnapshot("paused", 0.0, rate)
                    suppress(800)
                    player.pause(0.0)
                    player.seekTo(0.0)
                    // 先乐观更新参考文件名 / 世代（members 马上会带着完整 ref* 覆盖），
                    // 避免 banner 在 members 到达前仍显示旧参考名。
                    if (switchedFile.isNotBlank() || switchedEpoch > verifyState.videoEpoch) {
                        verifyState = verifyState.copy(
                            refFile = switchedFile.ifBlank { verifyState.refFile },
                            videoEpoch = maxOf(verifyState.videoEpoch, switchedEpoch)
                        )
                    }
                    diagnostics.event(
                        "signaling",
                        "recv sync switchVideo op=$operator file=$switchedFile epoch=$switchedEpoch"
                    )
                    listener.onVerifyStateChanged(verifyState, latestMembers)
                    listener.onRemoteVideoSwitched(operator, switchedFile, switchedEpoch)
                    return
                }
                val stateChanged = roomState != state
                val local = player.currentPos()
                // 位置防护：0 或非法值只在"本来就在片头"时才相信。
                // 对端偶尔会把读不到 time-pos 的 0 报上来，跟着 seek(0) 就是"跳回片头"。
                if (pos.isNaN() || pos < 0 || (pos <= 0.05 && local > 5.0)) {
                    pos = local
                }
                rememberSnapshot(state, pos, rate)
                if (awaitingResumeChoice) {
                    roomState = state
                    pendingStart = state == "playing"
                    return
                }
                // 状态变化时严一点（人对播放/暂停敏感），纯位置同步时松一点（避免频繁 seek 卡顿）
                val threshold = if (stateChanged) 0.5 else 1.0
                val needSeek = Math.abs(local - pos) > threshold
                // 房间状态没变但收到回执 = 其它成员调了进度或倍速。通知 UI 取消本地未提交的
                // 滑动预览，否则用户松手时会把朋友刚调好的进度覆盖回去。
                if (!stateChanged) listener.onRemoteSeek(pos)
                roomState = state
                pendingStart = false
                suppress(400)
                // Issue #18：服务端因片源不一致自动暂停（sync{state:"paused", reason:"fileMismatch"}）。
                if (reason == "fileMismatch") {
                    if (needSeek) player.seekTo(pos)
                    player.pause(pos)
                    listener.onFileMismatchBlocked(playBlockReason() ?: "片源校验未通过，已暂停播放")
                    return
                }
                // Issue #18：自身片源不一致时绝不跟随远端 playing（保持暂停并提示）。
                if (state == "playing" && isSelfFileMismatched()) {
                    if (needSeek) player.seekTo(pos)
                    player.pause(pos)
                    listener.onFileMismatchBlocked(playBlockReason() ?: "你的片源与房间不一致，无法跟随播放")
                    return
                }
                if (needSeek) player.seekTo(pos)
                if (state == "playing") player.play(pos, rate) else player.pause(pos)
                // 服务端 seek 防抖定时器会把最终位置再广播一次（operator 仍是发起者）。
                // 发起端已经显示过"你跳转到了"，这里不能再说成"某某调整了播放"。
                if (operator != playerName) {
                    listener.onNotice(
                        when {
                            stateChanged -> "$operator ${if (state == "playing") "播放了" else "暂停了"} @${fmt(pos)}"
                            needSeek -> "$operator 调整了进度到 ${fmt(pos)}"
                            else -> "$operator 调整了播放"
                        }
                    )
                }
            }
            "forceSeek" -> {
                if (syncSuspended || awaitingResumeChoice) return
                var pos = m.optDouble("position", 0.0)
                diagnostics.event("signaling", "recv forceSeek pos=$pos")
                // 纠偏也不能盲从：明显不合理的 0 视为服务端脏数据
                if (pos.isNaN() || pos < 0 || (pos <= 0.05 && player.currentPos() > 5.0)) {
                    return
                }
                listener.onRemoteSeek(pos)
                pendingStart = false
                suppress(400)
                player.seekTo(pos)
                listener.onNotice("服务器纠偏 → ${fmt(pos)}")
            }
            "members" -> {
                val members = Protocol.parseMembers(m.optJSONArray("members"))
                val vs = Protocol.parseRoomVerifyState(m)
                verifyState = vs
                latestMembers = members
                listener.onMembers(members)
                listener.onVerifyStateChanged(vs, members)
            }
            "join" -> {
                val name = m.optString("name")
                diagnostics.event("signaling", "recv join name=$name")
                listener.onNotice("$name 加入了房间")
            }
            "leave" -> {
                val name = m.optString("name")
                diagnostics.event("signaling", "recv leave name=$name")
                listener.onNotice("$name 离开了房间")
            }
            "joinError" -> {
                diagnostics.event(
                    "signaling",
                    "recv joinError: ${m.optString("error", "加入失败")}"
                )
                listener.onJoinError(m.optString("error", "加入失败"))
                close()
            }
            "error" -> {
                val code = m.optString("code")
                val errText = m.optString("error")
                diagnostics.event("signaling", "recv error: code=$code text=$errText")
                // Issue #18：片源校验拦住播放 / 播放中被自动暂停 → 本机弹回暂停并提示。
                if (code == "FILE_MISMATCH") {
                    suppress(500)
                    if (!syncSuspended && !awaitingResumeChoice) {
                        player.pause(player.currentPos())
                    }
                    roomState = "paused"
                    pendingStart = false
                    listener.onFileMismatchBlocked(errText.ifBlank { playBlockReason() ?: "片源校验未通过，无法播放" })
                    return
                }
                if (code == "HOST_ONLY") {
                    listener.onNotice(errText.ifBlank { "只有房主可以修改校验模式" })
                    return
                }
                listener.onNotice("服务器: $errText")
            }
        }
    }

    // ---------- 本地操作上报（由 PlayerAdapter 回调触发） ----------

    fun onLocalPlay() {
        Log.i(TAG, "onLocalPlay hello=${helloReceived.get()} suppress=${suppressed()} roomState=$roomState")
        diagnostics.event(
            "playback",
            "local play pos=${player.currentPos()} rate=${player.currentRate()} " +
                "hello=${helloReceived.get()} suppress=${suppressed()} roomState=$roomState"
        )
        if (syncSuspended || awaitingResumeChoice) return
        // Issue #18 房间级播放拦截：有参考片源且任一在线成员不是 ok → 不发 play，保持暂停并告警。
        if (isPlayBlockedByFileMismatch()) {
            val reason = playBlockReason() ?: "片源校验未通过，无法播放"
            Log.i(TAG, "onLocalPlay blocked by file mismatch: $reason")
            diagnostics.event("playback", "local play blocked by file mismatch")
            suppress(500)
            player.pause(player.currentPos())
            listener.onFileMismatchBlocked(reason)
            return
        }
        alignPending = false
        pendingStart = false
        if (!helloReceived.get() || suppressed()) return
        var pos = player.currentPos()
        if (roomState == "playing") {
            val roomPos = currentSnapshotPos()
            val duration = player.durationSec()
            // 本机起播位置明显落后房间（对齐后停着、隔了一会儿才点播放）：
            // 先跳到房间当前进度再上报，避免拿旧位置发 play 把对方拽回去。
            if (duration > 0 && roomPos <= duration + 1.0 && Math.abs(roomPos - pos) > 1.0) {
                suppress(600)
                player.seekTo(roomPos)
                pos = roomPos
                rememberSnapshot("playing", pos, player.currentRate())
                send(Protocol.play(pos, player.currentRate()))
                sendMemberState("playing")
                listener.onNotice("已跟随房间进度 ${fmt(pos)} 继续播放")
                return
            }
            return
        }
        roomState = "playing"
        rememberSnapshot("playing", pos, player.currentRate())
        send(Protocol.play(pos, player.currentRate()))
        sendMemberState("playing")
        listener.onNotice("你播放了 @${fmt(pos)}")
    }

    fun onLocalPause() {
        Log.i(TAG, "onLocalPause hello=${helloReceived.get()} suppress=${suppressed()} roomState=$roomState buffering=${player.isBuffering()}")
        diagnostics.event(
            "playback",
            "local pause pos=${player.currentPos()} buffering=${player.isBuffering()} " +
                "hello=${helloReceived.get()} suppress=${suppressed()} roomState=$roomState"
        )
        if (syncSuspended || awaitingResumeChoice) return
        pendingStart = false
        if (!helloReceived.get() || suppressed()) return
        // 缓冲/卡顿不是暂停，别把全房间停住
        if (player.isBuffering()) return
        if (roomState == "paused") return
        roomState = "paused"
        rememberSnapshot("paused", player.currentPos(), player.currentRate())
        send(Protocol.pause(player.currentPos()))
        sendMemberState("paused")
        listener.onNotice("你暂停了 @${fmt(player.currentPos())}")
    }

    fun onLocalSeek(pos: Double) {
        Log.i(TAG, "onLocalSeek pos=$pos hello=${helloReceived.get()} suppress=${suppressed()}")
        diagnostics.event(
            "playback",
            "local seek pos=$pos hello=${helloReceived.get()} suppress=${suppressed()}"
        )
        if (syncSuspended || awaitingResumeChoice) return
        alignPending = false
        pendingStart = false
        if (!helloReceived.get() || suppressed()) return
        rememberSnapshot(roomState, pos, player.currentRate())
        send(Protocol.seek(pos))
        listener.onNotice("你跳转到了 ${fmt(pos)}")
    }

    /**
     * 倍速没有单独协议消息，沿用 play 的 rate 字段：
     * 只在房间处于播放中时上报，避免暂停时选倍速把全房间意外拉起。
     * 暂停时设置的倍速会留在本地，下一次 play 时随 rate 一起同步。
     */
    fun onLocalRateChanged(rate: Float) {
        Log.i(TAG, "onLocalRateChanged rate=$rate hello=${helloReceived.get()} roomState=$roomState")
        diagnostics.event(
            "playback",
            "local rate=$rate hello=${helloReceived.get()} " +
                "suppress=${suppressed()} roomState=$roomState"
        )
        if (syncSuspended || awaitingResumeChoice) return
        if (!helloReceived.get() || suppressed()) return
        if (roomState != "playing") return
        rememberSnapshot("playing", player.currentPos(), rate)
        send(Protocol.play(player.currentPos(), rate))
        listener.onNotice("你调整了 ${String.format(Locale.CHINA, "%.2f", rate)}× 倍速")
    }

    fun onBufferingChanged(buffering: Boolean) {
        if (syncSuspended) return
        if (!helloReceived.get()) return
        send(Protocol.memberState(if (buffering) "buffering" else if (player.isPlaying()) "playing" else "paused"))
    }

    /** 切后台期间暂停应用远端 seek/play 与位置心跳。 */
    fun setSyncSuspended(suspended: Boolean) {
        Log.i(TAG, "syncSuspended=$suspended")
        diagnostics.event("playback", "sync suspended=$suspended")
        syncSuspended = suspended
    }

    fun setAwaitingResumeChoice(awaiting: Boolean) {
        Log.i(TAG, "awaitingResumeChoice=$awaiting")
        awaitingResumeChoice = awaiting
        if (awaiting) alignPending = false
    }

    /** 回前台后按最近快照对齐位置，但不自动播放；服务器的新 hello/sync 到达后会再校正。 */
    fun applySnapshotNow() {
        if (!helloReceived.get()) {
            listener.onNotice("已回到前台，连接恢复后自动对齐")
            return
        }
        val pos = currentSnapshotPos()
        diagnosticsAlign("auto align", pos)
        if (applySnapshot(snapshotState, pos)) {
            listener.onNotice("已对齐到房间进度 ${fmt(pos)}")
        }
    }

    fun needsResumeChoice(savedPosition: Double): Boolean? {
        if (!helloReceived.get()) return null
        return snapshotState == "playing" || abs(currentSnapshotPos() - savedPosition) > 1.0
    }

    /** 「跟随」：只把本机对齐到房间当前进度并开始播放，不发 seek，不影响对方。 */
    fun followRoomNow() {
        if (!helloReceived.get()) {
            listener.onNotice("连接恢复后即可跟随房间进度")
            return
        }
        val pos = currentSnapshotPos()
        diagnosticsAlign("follow", pos)
        if (snapshotState != "playing") {
            // 房间本身是暂停的，没有「正在播的进度」可跟，只对齐位置。
            if (applySnapshot(snapshotState, pos)) {
                listener.onNotice("房间已暂停，已对齐到 ${fmt(pos)}，按播放开始")
            }
            return
        }
        suppress(600)
        val duration = player.durationSec()
        if (duration <= 0) {
            alignPending = true
            roomState = "paused"
            player.pause(player.currentPos())
            return
        }
        if (pos > duration + 1.0) {
            // 快照在后台期间被外推过头，不能硬拉片尾；保持暂停并让用户知道片源可能不一致。
            alignPending = false
            pendingStart = false
            roomState = "paused"
            player.pause(player.currentPos())
            listener.onNotice(
                "房间进度 ${fmt(pos)} 超出本地影片长度 ${fmt(duration)}，已暂停；请确认双方是同一片源"
            )
            return
        }
        val safePos = pos.coerceIn(0.0, duration)
        roomState = "playing"
        pendingStart = false
        rememberSnapshot("playing", safePos, snapshotRate)
        player.seekTo(safePos)
        player.play(safePos, snapshotRate)
        listener.onNotice("已跟随房间进度 ${fmt(safePos)}")
    }

    /** 「复位」：房间级暂停到指定位置，双方一起回到该时间点并暂停，等用户再按播放。 */
    fun resetRoomTo(pos: Double) {
        if (!helloReceived.get()) {
            listener.onNotice("连接恢复后才能复位")
            return
        }
        suppress(600)
        roomState = "paused"
        pendingStart = false
        val duration = player.durationSec()
        val target = if (duration > 0) pos.coerceIn(0.0, duration) else pos
        rememberSnapshot("paused", target, snapshotRate)
        player.seekTo(target)
        player.pause(target)
        send(Protocol.pause(target))
        sendMemberState("paused")
        listener.onNotice("已复位到 ${fmt(target)}，可以开始播放")
    }

    /** 播放器 READY 回调：补上因未就绪而跳过的对齐。 */
    fun onPlayerReady() {
        if (!alignPending || syncSuspended || awaitingResumeChoice) return
        alignPending = false
        val pos = currentSnapshotPos()
        diagnosticsAlign("deferred align", pos)
        applySnapshot(snapshotState, pos)
    }

    private fun diagnosticsAlign(tag: String, pos: Double) {
        Log.i(TAG, "$tag state=$snapshotState pos=$pos rate=$snapshotRate")
    }

    private fun rememberSnapshot(state: String, pos: Double, rate: Float) {
        snapshotState = state
        snapshotPosition = pos
        snapshotRate = rate
        snapshotAtMs = System.currentTimeMillis()
    }

    private fun sanitizeSnapshotPos(pos: Double): Double =
        if (pos.isNaN() || pos.isInfinite() || pos < 0 || pos > 24 * 3600) 0.0 else pos

    private fun currentSnapshotPos(): Double {
        if (snapshotState != "playing" || snapshotAtMs <= 0L) return snapshotPosition
        val elapsed = (System.currentTimeMillis() - snapshotAtMs) / 1000.0
        return (snapshotPosition + elapsed.coerceAtLeast(0.0) * snapshotRate).coerceAtLeast(0.0)
    }

    private fun applySnapshot(state: String, pos: Double): Boolean {
        // 与 sync 分支同一道防线：明显是“读不到进度”的 0，不把本机拉回片头。
        val safePos = if (pos <= 0.05 && player.currentPos() > 5.0) player.currentPos() else pos
        suppress(600)
        val duration = player.durationSec()
        if (duration <= 0) {
            // 播放器还没就绪：只停本机，等 READY 后由 onPlayerReady 补对齐。
            alignPending = true
            pendingStart = false
            roomState = "paused"
            player.pause(player.currentPos())
            Log.i(TAG, "align deferred; player not ready state=$state pos=$safePos")
            return false
        }
        if (safePos > duration + 1.0) {
            // 本机片源更短，只停本机；roomState 保持 paused，避免把暂停广播给全房间。
            alignPending = false
            pendingStart = false
            roomState = "paused"
            player.pause(player.currentPos())
            Log.i(TAG, "align blocked pos=$safePos duration=$duration state=$state")
            listener.onNotice(
                "房间进度 ${fmt(safePos)} 超出本地影片长度 ${fmt(duration)}，已暂停；请确认双方是同一片源"
            )
            return false
        }
        alignPending = false
        player.seekTo(safePos)
        // 只对齐位置、不自动起播；房间是否在播由用户按播放键决定。
        // roomState 保持房间真实状态，便于用户按播放时判断是否需要发 play。
        roomState = state
        player.pause(safePos)
        // 房间在播而本机停着，属于“等待用户起播”，心跳按房间位置上报。
        pendingStart = state == "playing"
        return true
    }

    /** 本地暂停时只上报一次成员状态，不广播 pause。 */
    fun notifyLocalPaused() {
        if (!helloReceived.get()) return
        sendMemberState("paused")
    }

    fun sendFileInfo(name: String, duration: Double, size: Long = 0L, fileHash: String = "") {
        lastFileName = name
        lastFileSize = size
        lastFileDuration = duration
        lastFileHash = fileHash
        fileInfoPending = true
        send(Protocol.fileInfo(name, duration, size, fileHash))
    }

    /**
     * Issue #16 房内换片：发送 switchVideo（不离开房间、不断开语音）。
     * 服务端 videoEpoch++、把房间参考换成发起者的新片源（refSwitcher=自己）、房间重置 paused @ 0，
     * 并向其他在线成员广播 sync{reason:"switchVideo"} + members（他们变 pending）。
     * 同时缓存 lastFile*，重连后 replayFileInfoIfPending 用最近一次片源信息恢复（服务端按同文件更新参考）。
     * duration 未知时传 0：由调用方在播放器 READY 后补发 fileInfo 更新 refDuration（docs §13.3）。
     */
    fun sendSwitchVideo(name: String, duration: Double, size: Long = 0L, fileHash: String = "") {
        lastFileName = name
        lastFileSize = size
        lastFileDuration = duration
        lastFileHash = fileHash
        fileInfoPending = true
        suppress(600)
        send(Protocol.switchVideo(name, duration, size, fileHash))
    }

    /**
     * Issue #16 房内换片：最近一次上报（fileInfo / switchVideo）的片源信息，供 UI 在
     * 播放器 READY 后补报 duration 用。返回 null 表示还没有上报过。
     */
    fun lastFileInfoReply(): FileInfoSnapshot? {
        if (!fileInfoPending && lastFileName.isEmpty() && lastFileHash.isEmpty() && lastFileDuration <= 0.0) {
            return null
        }
        return FileInfoSnapshot(lastFileName, lastFileDuration, lastFileSize, lastFileHash, fileInfoPending)
    }

    /**
     * Issue #16 房内换片：用户选好新视频后，按 docs §13.5 决策发 switchVideo 还是只发 fileInfo。
     * 等价于 [shouldInitiateRoomSwitch]（直接取 SyncEngine 最近一次 hello / members 的
     * verifyState 与成员列表）；未进房 / 未收到 hello 时房间没有参考，返回 true。
     */
    fun shouldInitiateRoomSwitch(): Boolean =
        shouldInitiateRoomSwitch(verifyState, latestMembers, playerName)

    /** Issue #18：仅房主可发送；非房主由服务端回 error{code:"HOST_ONLY"}。 */
    fun sendRoomConfig(verifyMode: String) {
        Log.i(TAG, "sendRoomConfig verifyMode=$verifyMode")
        send(Protocol.roomConfig(verifyMode))
    }

    /**
     * Issue #18：重连时把最近一次 fileInfo 原样 replay（服务端按同一文件更新，
     * 不会触发"文件变化清空哈希"）。还没有上报过任何片源信息时什么都不发。
     */
    private fun replayFileInfoIfPending() {
        if (!fileInfoPending) return
        Log.i(TAG, "replay fileInfo file=$lastFileName duration=$lastFileDuration size=$lastFileSize hashLen=${lastFileHash.length}")
        diagnostics.event("signaling", "replay fileInfo file=$lastFileName size=$lastFileSize hashLen=${lastFileHash.length}")
        send(Protocol.fileInfo(lastFileName, lastFileDuration, lastFileSize, lastFileHash))
    }

    fun currentVerifyState(): RoomVerifyState = verifyState

    fun currentMembers(): List<MemberInfo> = latestMembers

    /** 房间是否已具备可校验的参考片源（refHash 非空或 refDuration > 0）。 */
    fun hasReferenceFile(): Boolean = verifyState.hasReference()

    /** Issue #16：房间是否已建立参考片源（refHash / refDuration / refFile 任一非空，与服务端 roomHasRef 同口径）。 */
    fun hasRoomReference(): Boolean = verifyState.hasRoomRef()

    /** 当前连接使用的昵称（判断"自己"那一行 / refSwitcher 是否是自己）。 */
    fun selfName(): String = playerName

    /**
     * Issue #18 房间级拦截：房间有参考片源时，只要有任意在线成员 fileMatch != "ok"
     * （含 pending —— 与服务端 play 拦截口径一致），本机就不允许发起播放。
     */
    fun isPlayBlockedByFileMismatch(): Boolean {
        val vs = verifyState
        if (!vs.readyForPlay()) return false
        return latestMembers.any { !isMatchOk(it) }
    }

    /** 本机成员是否片源不一致（用于拒绝跟随远端 playing）。 */
    fun isSelfFileMismatched(): Boolean {
        val vs = verifyState
        if (!vs.readyForPlay()) return false
        val self = latestMembers.firstOrNull { it.name == playerName } ?: return false
        return !isMatchOk(self)
    }

    private fun isMatchOk(m: MemberInfo): Boolean = m.fileMatch.equals("ok", ignoreCase = true)

    /** 不一致 / 待校验成员列表（用于 UI 提醒与拦截文案）。 */
    fun mismatchedMembers(): List<MemberInfo> {
        if (!verifyState.readyForPlay()) return emptyList()
        return latestMembers.filter { !isMatchOk(it) }
    }

    /** 面向用户的拦截原因（null 表示未被拦截）。 */
    fun playBlockReason(): String? {
        if (!isPlayBlockedByFileMismatch()) return null
        val vs = verifyState
        val bad = mismatchedMembers()
        val detail = bad.joinToString("、") { m ->
            val tag = if (m.fileMatch.equals("pending", ignoreCase = true)) "待校验" else "不一致"
            "${m.name}($tag)"
        }
        val suffix = if (isSelfFileMismatched()) "；你的片源与房间不一致，请更换为同一片源" else ""
        return "片源校验未通过，无法播放（当前模式：${vs.verifyModeLabel()}）；" +
            "以下成员片源不一致或尚未上报：$detail$suffix"
    }

    /** 立刻同步成员状态（有变化才发），避免界面要等下一次心跳才更新 */
    private fun sendMemberState(st: String) {
        if (st == lastSentMemberState) return
        lastSentMemberState = st
        send(Protocol.memberState(st))
    }

    fun send(text: String) {
        val safe = safeForLog(text)
        if (safe.isNotBlank()) {
            Log.i(TAG, "send $safe")
            diagnostics.event("send", safe)
        }
        ws?.send(text)
    }

    private fun safeForLog(text: String): String {
        val message = try {
            JSONObject(text)
        } catch (_: Exception) {
            return text.take(180)
        }
        if (message.optString("type") == "join") {
            return "join room=${message.optString("room")} " +
                "name=${message.optString("name")} password=*** " +
                "action=${message.optString("action").ifBlank { "-" }}"
        }
        if (message.optString("type") == "heartbeat") {
            heartbeatCount++
            if (heartbeatCount % 6 != 0) return ""
            return "heartbeat pos=${message.optDouble("position")} " +
                "(30s summary)"
        }
        return text.take(180)
    }

    private fun fmt(d: Double) = String.format("%d:%02d", (d / 60).toInt(), (d % 60).toInt())

    fun close() {
        closed = true
        main.removeCallbacks(hb)
        diagnostics.event("signaling", "close")
        send(Protocol.leave())
        ws?.close(1000, "bye")
        client.dispatcher.executorService.shutdown()
    }

    fun startHeartbeat() {
        main.postDelayed(hb, HB_INTERVAL)
    }
}
