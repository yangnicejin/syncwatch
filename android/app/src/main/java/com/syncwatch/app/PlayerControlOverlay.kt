package com.syncwatch.app

import android.content.Context
import android.content.res.ColorStateList
import android.os.Handler
import android.os.Looper
import android.util.AttributeSet
import android.view.LayoutInflater
import android.view.View
import android.widget.FrameLayout
import android.widget.ImageButton
import android.widget.ImageView
import android.widget.LinearLayout
import android.widget.SeekBar
import android.widget.TextClock
import android.widget.TextView
import java.util.Locale
import kotlin.math.roundToInt

/**
 * 播放页的自定义控制层。
 *
 * 只负责展示与用户意图，不直接操作 ExoPlayer 或 SyncEngine；
 * 所有实际动作通过 [Listener] 交回 MainActivity，避免 UI 和同步链路耦合。
 */
class PlayerControlOverlay @JvmOverloads constructor(
    context: Context,
    attrs: AttributeSet? = null,
    defStyleAttr: Int = 0
) : FrameLayout(context, attrs, defStyleAttr) {

    interface Listener {
        fun onBack()
        fun onTogglePlay()
        fun onSeekRelative(deltaSeconds: Int)
        fun onSeekBarStart()
        fun onSeekBarPreview(positionMs: Long)
        fun onSeekBarCommit(positionMs: Long)
        fun onToggleFullscreen()
        fun onToggleLock()
        fun onOpenMembers()
        fun onCopyRoom()
        fun onSpeed()
        fun onToggleVoiceMic()
        fun onToggleVoiceMute()
        /** issue #6：语音通话开关（与通话音量滑杆同一个控件） */
        fun onToggleVoiceEnabled(on: Boolean)
        /** issue #6 / #7：语音通话音量 0–200% */
        fun onVoiceVolumeChange(pct: Int)
        /** issue #11：视频音量 0–100%（ExoPlayer.volume） */
        fun onVideoVolumeChanged(pct: Int)
        fun onResumeReset()
        fun onResumeFollow()
        /** Issue #18：片源不一致横幅上的「更换片源」（Issue #16：改为房内换片，不离开房间） */
        fun onChangeFile() {}
        /** Issue #16：顶栏「切换视频」——房内换片（不离开房间、不断开语音） */
        fun onSwitchVideo() {}
    }

    var listener: Listener? = null

    private val topBar: View
    private val bottomBar: View
    private val centerControls: View
    private val titleView: TextView
    private val clock: TextClock
    private val roomBadge: TextView
    private val btnBack: ImageButton
    private val btnPlayPause: ImageButton
    private val btnReplay10: View
    private val btnForward10: View
    private val btnLock: ImageButton
    private val btnMembers: ImageButton
    private val btnFullscreen: ImageButton
    /** Issue #16：顶栏「切换视频」按钮（房内换片） */
    private val btnSwitchVideo: TextView
    private val btnVoice: ImageButton
    private val btnVoiceMute: ImageButton
    private val btnVoiceVolume: ImageButton
    /** issue #11：音量弹层打开时盖住整个画面的透明遮罩（拦截底层手势） */
    private val voicePanelBackdrop: View
    private val voicePanel: View
    private val voicePanelState: TextView
    private val voiceSwitch: android.widget.Switch
    private val voiceVolumeLabel: TextView
    private val voiceVolumeSeek: SeekBar
    private val videoVolumeLabel: TextView
    private val videoVolumeSeek: SeekBar
    private val btnSpeed: TextView
    private val seekBar: SeekBar
    private val currentTime: TextView
    private val totalTime: TextView
    private val resumeChoiceBar: View
    private val resumeChoiceHint: TextView
    private val btnResumeReset: TextView
    private val btnResumeFollow: TextView
    private val seekPreviewCard: View
    private val previewTargetTime: TextView
    private val previewDelta: TextView
    private val gestureFeedback: View
    private val feedbackValue: TextView
    private val feedbackLabel: TextView
    /** Issue #18：片源不一致拦截横幅（位于控制层显隐容器之外，非全屏 / 全屏都始终可见）。 */
    private val fileMismatchBanner: View
    private val fileMismatchBannerText: TextView
    private val fileMismatchChangeButton: TextView

    private val hideHandler = Handler(Looper.getMainLooper())
    private val hideControlsRunnable = Runnable { hideControls() }

    private var durationMs = 0L
    private var isPlaying = false
    private var isBuffering = false
    private var isScrubbing = false
    private var cancelScrubOnRelease = false
    private var isFullscreen = false
    private var isLocked = false
    private var isPanelOpen = false
    /** 语音小面板是否展开（issue #6 / #7）：展开时不让控制条自动隐藏，否则拖滑杆时整块消失 */
    private var voicePanelOpen = false
    /** 防止"由代码回填开关状态"再次触发 listener 造成回环 */
    private var suppressVoiceSwitchCallback = false
    /** issue #11：代码回填视频音量滑杆时不再回调 listener */
    private var suppressVideoVolumeCallback = false
    private var resumeChoiceVisible = false
    private var fileMismatchBannerActive = false
    private var speed = 1.0f
    /** v1.0：平板态。成员按钮只在"手机 + 全屏"出现（平板成员常列在右栏，P0-A4）。 */
    private var tablet = false

    init {
        LayoutInflater.from(context).inflate(R.layout.view_player_controller, this, true)

        topBar = findViewById(R.id.controllerTopBar)
        bottomBar = findViewById(R.id.controllerBottomBar)
        centerControls = findViewById(R.id.centerControls)
        titleView = findViewById(R.id.controllerTitle)
        clock = findViewById(R.id.controllerClock)
        roomBadge = findViewById(R.id.controllerRoomBadge)
        btnBack = findViewById(R.id.btnControllerBack)
        btnPlayPause = findViewById(R.id.btnPlayPause)
        btnReplay10 = findViewById(R.id.btnReplay10)
        btnForward10 = findViewById(R.id.btnForward10)
        btnLock = findViewById(R.id.btnControllerLock)
        btnMembers = findViewById(R.id.btnControllerMembers)
        btnFullscreen = findViewById(R.id.btnFullscreen)
        btnSwitchVideo = findViewById(R.id.btnControllerSwitchVideo)
        btnVoice = findViewById(R.id.btnVoice)
        btnVoiceMute = findViewById(R.id.btnVoiceMute)
        btnVoiceVolume = findViewById(R.id.btnVoiceVolume)
        voicePanelBackdrop = findViewById(R.id.voicePanelBackdrop)
        voicePanel = findViewById(R.id.voicePanel)
        voicePanelState = findViewById(R.id.voicePanelState)
        voiceSwitch = findViewById(R.id.voiceSwitch)
        voiceVolumeLabel = findViewById(R.id.voiceVolumeLabel)
        voiceVolumeSeek = findViewById(R.id.voiceVolumeSeek)
        videoVolumeLabel = findViewById(R.id.videoVolumeLabel)
        videoVolumeSeek = findViewById(R.id.videoVolumeSeek)
        btnSpeed = findViewById(R.id.btnSpeed)
        seekBar = findViewById(R.id.playerSeekBar)
        currentTime = findViewById(R.id.currentTime)
        totalTime = findViewById(R.id.totalTime)
        resumeChoiceBar = findViewById(R.id.resumeChoiceBar)
        resumeChoiceHint = findViewById(R.id.resumeChoiceHint)
        btnResumeReset = findViewById(R.id.btnResumeReset)
        btnResumeFollow = findViewById(R.id.btnResumeFollow)
        seekPreviewCard = findViewById(R.id.seekPreviewCard)
        previewTargetTime = findViewById(R.id.previewTargetTime)
        previewDelta = findViewById(R.id.previewDelta)
        gestureFeedback = findViewById(R.id.gestureFeedback)
        feedbackValue = findViewById(R.id.feedbackValue)
        feedbackLabel = findViewById(R.id.feedbackLabel)
        fileMismatchBanner = findViewById(R.id.fileMismatchBanner)
        fileMismatchBannerText = findViewById(R.id.fileMismatchBannerText)
        fileMismatchChangeButton = findViewById(R.id.btnFileMismatchChange)

        btnBack.setOnClickListener {
            revealControls()
            listener?.onBack()
        }
        // issue #11：遮罩会先于 gestureLayer 吃到点击；点它只收起弹层，不触发暂停/播放/跳转。
        voicePanelBackdrop.setOnClickListener {
            setVoicePanelVisible(false)
        }
        btnPlayPause.setOnClickListener {
            if (voicePanelOpen) return@setOnClickListener
            revealControls()
            listener?.onTogglePlay()
        }
        btnReplay10.setOnClickListener {
            revealControls()
            listener?.onSeekRelative(-10)
        }
        btnForward10.setOnClickListener {
            revealControls()
            listener?.onSeekRelative(10)
        }
        btnLock.setOnClickListener {
            listener?.onToggleLock()
        }
        btnMembers.setOnClickListener {
            revealControls()
            listener?.onOpenMembers()
        }
        btnFullscreen.setOnClickListener {
            revealControls()
            listener?.onToggleFullscreen()
        }
        btnSwitchVideo.setOnClickListener {
            revealControls()
            listener?.onSwitchVideo()
        }
        btnSpeed.setOnClickListener {
            revealControls()
            listener?.onSpeed()
        }
        btnVoice.setOnClickListener {
            revealControls()
            listener?.onToggleVoiceMic()
        }
        btnVoiceMute.setOnClickListener {
            revealControls()
            listener?.onToggleVoiceMute()
        }
        btnVoiceVolume.setOnClickListener {
            revealControls()
            setVoicePanelVisible(!voicePanelOpen)
        }
        voiceSwitch.setOnCheckedChangeListener { _, checked ->
            if (suppressVoiceSwitchCallback) return@setOnCheckedChangeListener
            revealControls()
            listener?.onToggleVoiceEnabled(checked)
        }
        voiceVolumeSeek.setOnSeekBarChangeListener(object : SeekBar.OnSeekBarChangeListener {
            override fun onProgressChanged(bar: SeekBar?, progress: Int, fromUser: Boolean) {
                if (!fromUser) return
                voiceVolumeLabel.text =
                    context.getString(R.string.voice_volume_label) + " $progress%"
                listener?.onVoiceVolumeChange(progress)
            }

            override fun onStartTrackingTouch(bar: SeekBar?) = cancelAutoHide()

            override fun onStopTrackingTouch(bar: SeekBar?) = scheduleAutoHide()
        })
        videoVolumeSeek.setOnSeekBarChangeListener(object : SeekBar.OnSeekBarChangeListener {
            override fun onProgressChanged(bar: SeekBar?, progress: Int, fromUser: Boolean) {
                if (!fromUser || suppressVideoVolumeCallback) return
                videoVolumeLabel.text =
                    context.getString(R.string.video_volume_label) + " $progress%"
                listener?.onVideoVolumeChanged(progress)
            }

            override fun onStartTrackingTouch(bar: SeekBar?) = cancelAutoHide()

            override fun onStopTrackingTouch(bar: SeekBar?) = scheduleAutoHide()
        })
        btnResumeReset.setOnClickListener { listener?.onResumeReset() }
        btnResumeFollow.setOnClickListener { listener?.onResumeFollow() }
        fileMismatchChangeButton.setOnClickListener {
            revealControls()
            listener?.onChangeFile()
        }
        // 点横幅本身只把告警显到最前（不穿透到手势层误触播放/暂停），不改变任何同步状态。
        fileMismatchBanner.setOnClickListener {
            revealControls()
            if (fileMismatchBannerText.text.isNotBlank()) {
                android.widget.Toast.makeText(context, fileMismatchBannerText.text, android.widget.Toast.LENGTH_SHORT).show()
            }
        }
        roomBadge.setOnClickListener {
            listener?.onCopyRoom()
        }

        seekBar.setOnSeekBarChangeListener(object : SeekBar.OnSeekBarChangeListener {
            override fun onProgressChanged(bar: SeekBar?, progress: Int, fromUser: Boolean) {
                if (!fromUser) return
                val target = progressToPosition(progress)
                currentTime.text = formatTime(target)
                listener?.onSeekBarPreview(target)
            }

            override fun onStartTrackingTouch(bar: SeekBar?) {
                isScrubbing = true
                cancelScrubOnRelease = false
                cancelAutoHide()
                listener?.onSeekBarStart()
            }

            override fun onStopTrackingTouch(bar: SeekBar?) {
                isScrubbing = false
                if (!cancelScrubOnRelease) {
                    val target = progressToPosition(bar?.progress ?: 0)
                    listener?.onSeekBarCommit(target)
                }
                cancelScrubOnRelease = false
                scheduleAutoHide()
            }
        })
        // issue #11：弹层打开时进度条的触摸一律消费掉，防止误触改进度。
        seekBar.setOnTouchListener { _, _ -> voicePanelOpen }

        setFullscreen(false)
        updatePlayIcon()
    }

    fun setTitle(title: String) {
        titleView.text = title.ifBlank { "正在播放" }
    }

    fun setRoomCode(code: String) {
        roomBadge.text = if (code.isBlank()) "房间码 —" else "房间码 $code"
    }

    fun setVoiceVisible(visible: Boolean) {
        val v = if (visible) View.VISIBLE else View.GONE
        btnVoice.visibility = v
        btnVoiceMute.visibility = v
        btnVoiceVolume.visibility = v
        if (!visible) setVoicePanelVisible(false)
    }

    /**
     * 语音通话状态（issue #6 / #7）：开关与音量滑杆是同一个控件，由 MainActivity 单向驱动。
     * 这里只回填显示，不回调 listener（suppressVoiceSwitchCallback 防回环）。
     */
    fun setVoiceState(enabled: Boolean, gainPct: Int) {
        val pct = gainPct.coerceIn(0, VoiceClient.MAX_GAIN_PCT)
        if (voiceSwitch.isChecked != enabled) {
            suppressVoiceSwitchCallback = true
            voiceSwitch.isChecked = enabled
            suppressVoiceSwitchCallback = false
        }
        voicePanelState.text = context.getString(
            if (enabled) R.string.voice_call_on else R.string.voice_call_off
        )
        voiceVolumeLabel.text = context.getString(R.string.voice_volume_label) + " $pct%"
        if (voiceVolumeSeek.progress != pct) voiceVolumeSeek.progress = pct
        voiceVolumeSeek.isEnabled = enabled
    }

    /**
     * issue #11：回填「视频音量」滑杆与百分比文案（由 MainActivity 单向驱动，不回调 listener）。
     * 与语音开关无关：语音关着时也能调视频音量。
     */
    fun setVideoVolume(pct: Int) {
        val safe = pct.coerceIn(0, 100)
        videoVolumeLabel.text = context.getString(R.string.video_volume_label) + " $safe%"
        if (videoVolumeSeek.progress != safe) {
            suppressVideoVolumeCallback = true
            videoVolumeSeek.progress = safe
            suppressVideoVolumeCallback = false
        }
    }

    /**
     * 展开/收起语音小面板（内含语音开关 + 通话音量滑杆 + 视频音量滑杆）。
     *
     * issue #11：展开时打开全屏透明遮罩 voicePanelBackdrop，把底层 gestureLayer 的
     * 点击/双击/横滑 seek/上下滑音量亮度全部挡住，同时屏蔽播放键与进度条，
     * 取消自动隐藏；收起时撤掉遮罩并恢复 scheduleAutoHide()。
     */
    fun setVoicePanelVisible(visible: Boolean) {
        voicePanelOpen = visible
        voicePanel.visibility = if (visible) View.VISIBLE else View.GONE
        voicePanelBackdrop.visibility = if (visible) View.VISIBLE else View.GONE
        if (visible) {
            cancelAutoHide()
        } else if (isPlaying && !isBuffering && !isScrubbing && !isPanelOpen && !isLocked) {
            scheduleAutoHide()
        }
    }

    fun isVoicePanelOpen(): Boolean = voicePanelOpen

    fun setMicOn(on: Boolean) {
        btnVoice.setImageResource(if (on) R.drawable.ic_mic else R.drawable.ic_mic_off)
        btnVoice.contentDescription = if (on) "关闭麦克风" else "打开麦克风"
        btnVoice.imageTintList = ColorStateList.valueOf(
            context.getColor(if (on) R.color.brand_light else R.color.text_secondary)
        )
    }

    /** 静音只作用于本机播放，不通知对方，也不退出语音房。 */
    fun setRemoteMuted(muted: Boolean) {
        btnVoiceMute.setImageResource(
            if (muted) R.drawable.ic_volume_off else R.drawable.ic_volume_up
        )
        btnVoiceMute.contentDescription = if (muted) "恢复对方语音" else "静音对方语音"
        btnVoiceMute.imageTintList = ColorStateList.valueOf(
            context.getColor(if (muted) R.color.brand_light else R.color.text_secondary)
        )
    }

    fun setResumeChoice(visible: Boolean, position: String = "", enabled: Boolean = true) {
        resumeChoiceVisible = visible
        resumeChoiceBar.visibility = if (visible) VISIBLE else GONE
        resumeChoiceHint.text = if (enabled) {
            "切出前：$position · 回前台不会自动播放"
        } else {
            "切出前：$position · 正在连接房间"
        }
        btnResumeReset.text = "复位到 $position"
        btnResumeReset.isEnabled = enabled
        btnResumeFollow.isEnabled = enabled
        btnPlayPause.isEnabled = !visible
        seekBar.isEnabled = !visible && durationMs > 0L
        if (visible) {
            cancelAutoHide()
            revealControls()
        } else {
            scheduleAutoHide()
        }
    }

    /**
     * Issue #18：片源不一致拦截横幅。
     * 横幅在控制器根布局里、不在显隐的 topBar/bottomBar 容器内，所以全屏 / 非全屏 / 控制层自动隐藏 /
     * 锁屏时都保持可见；只要有成员不一致就显示，且不会随自动隐藏消失。
     */
    fun setFileMismatchBanner(
        visible: Boolean,
        title: String = "",
        detail: String = "",
        actionText: String = ""
    ) {
        fileMismatchBannerActive = visible
        fileMismatchBanner.visibility = if (visible) VISIBLE else GONE
        if (visible) {
            val heading = title.ifBlank { context.getString(R.string.file_mismatch_banner_title) }
            fileMismatchBannerText.text = if (detail.isBlank()) heading else "$heading\n$detail"
            fileMismatchChangeButton.text = actionText.ifBlank {
                context.getString(R.string.file_mismatch_banner_action)
            }
        }
    }

    fun isFileMismatchBannerVisible(): Boolean = fileMismatchBannerActive

    fun setSpeed(rate: Float) {
        speed = rate
        btnSpeed.text = when {
            rate == rate.toInt().toFloat() -> String.format(Locale.CHINA, "%.1f×", rate)
            else -> String.format(Locale.CHINA, "%s×", rate.toString().trimEnd('0').trimEnd('.'))
        }
    }

    fun setPlaybackState(playing: Boolean, buffering: Boolean, duration: Long = durationMs) {
        isPlaying = playing
        isBuffering = buffering
        durationMs = duration.coerceAtLeast(0L)
        updatePlayIcon()
        // issue #11：弹层打开期间不自动隐藏
        if (playing && !buffering && !isScrubbing && !isPanelOpen && !voicePanelOpen) {
            scheduleAutoHide()
        } else {
            cancelAutoHide()
            if (!isLocked && !isPanelOpen && !voicePanelOpen) revealControls()
        }
    }

    fun updateProgress(positionMs: Long, duration: Long) {
        durationMs = duration.coerceAtLeast(0L)
        if (durationMs > 0) {
            totalTime.text = formatTime(durationMs)
        } else {
            totalTime.text = "00:00"
        }
        if (!isScrubbing) {
            currentTime.text = formatTime(positionMs.coerceAtLeast(0L))
            seekBar.isEnabled = !resumeChoiceVisible && durationMs > 0
            if (durationMs > 0) {
                seekBar.progress = ((positionMs.toDouble() / durationMs) * 1000)
                    .roundToInt()
                    .coerceIn(0, 1000)
            } else {
                seekBar.progress = 0
            }
        }
    }

    fun setFullscreen(fullscreen: Boolean) {
        isFullscreen = fullscreen
        // issue #12：全屏顶部控制栏显示当前真实时间（随控制栏整体显隐）
        clock.visibility = if (fullscreen) VISIBLE else GONE
        roomBadge.visibility = if (fullscreen) VISIBLE else GONE
        btnLock.visibility = if (fullscreen) VISIBLE else GONE
        // v1.0：平板没有成员抽屉（成员常列在右栏），所以成员按钮在平板上恒 GONE；
        // 手机保持 v0.6.2：只有全屏才出现（竖屏靠信息栏里的成员行）。
        btnMembers.visibility = if (!tablet && fullscreen) VISIBLE else GONE
        btnFullscreen.setImageResource(
            if (fullscreen) R.drawable.ic_fullscreen_exit else R.drawable.ic_fullscreen
        )
        btnFullscreen.contentDescription = if (fullscreen) "退出全屏" else "进入全屏"
    }

    /** 平板/手机切换（T11）：只重算与平板相关的可见性，其余状态一个字不改。 */
    fun setTabletMode(isTablet: Boolean) {
        if (tablet == isTablet) return
        tablet = isTablet
        setFullscreen(isFullscreen)
    }

    fun isFullscreen(): Boolean = isFullscreen

    fun setLocked(locked: Boolean) {
        isLocked = locked
        if (locked) setVoicePanelVisible(false)
        if (locked) {
            cancelAutoHide()
            hideControlsImmediately()
        } else {
            setVisibility(VISIBLE)
            alpha = 1f
            revealControls()
        }
    }

    fun isLocked(): Boolean = isLocked

    fun setPanelOpen(open: Boolean) {
        isPanelOpen = open
        if (open) {
            cancelAutoHide()
        } else if (isPlaying && !isBuffering && !isScrubbing && !voicePanelOpen) {
            scheduleAutoHide()
        }
    }

    /**
     * 全屏 edge-to-edge 后把安全区还给顶部与底部控制，避免刘海/系统栏压住按钮。
     * 非全屏时传 0，由正常窗口 inset 负责。
     */
    fun setSafeInsets(left: Int, top: Int, right: Int, bottom: Int) {
        topBar.setPadding(dp(6) + left, top, dp(6) + right, 0)
        val topParams = topBar.layoutParams
        topParams.height = dp(56) + top
        topBar.layoutParams = topParams
        bottomBar.setPadding(dp(12) + left, dp(4), dp(12) + right, dp(6) + bottom)
    }

    fun controlsVisible(): Boolean = visibility == VISIBLE && alpha > 0.05f

    fun revealControls() {
        if (isLocked) return
        hideHandler.removeCallbacks(hideControlsRunnable)
        visibility = VISIBLE
        animate().cancel()
        animate().alpha(1f).setDuration(140L).start()
        scheduleAutoHide()
    }

    fun toggleControls() {
        if (isLocked) return
        if (controlsVisible()) {
            hideControls()
        } else {
            revealControls()
        }
    }

    fun hideControls() {
        if (isLocked || isScrubbing || isPanelOpen || resumeChoiceVisible || voicePanelOpen) return
        if (!isPlaying || isBuffering) return
        if (!controlsVisible()) return
        hideHandler.removeCallbacks(hideControlsRunnable)
        animate().cancel()
        animate().alpha(0f).setDuration(150L).withEndAction {
            if (!isLocked) visibility = INVISIBLE
        }.start()
    }

    private fun hideControlsImmediately() {
        animate().cancel()
        alpha = 0f
        visibility = INVISIBLE
    }

    private fun scheduleAutoHide() {
        hideHandler.removeCallbacks(hideControlsRunnable)
        if (isPlaying && !isBuffering && !isScrubbing && !isPanelOpen && !isLocked &&
            !resumeChoiceVisible && !voicePanelOpen
        ) {
            hideHandler.postDelayed(hideControlsRunnable, AUTO_HIDE_MS)
        }
    }

    private fun cancelAutoHide() {
        hideHandler.removeCallbacks(hideControlsRunnable)
    }

    fun showSeekPreview(targetMs: Long, duration: Long, deltaMs: Long) {
        cancelAutoHide()
        durationMs = duration.coerceAtLeast(0L)
        val safeDelta = kotlin.math.abs(deltaMs)
        previewTargetTime.text = "${formatTime(targetMs)} / ${formatTime(durationMs)}"
        previewDelta.text = if (deltaMs >= 0) {
            "快进 +${formatClock(safeDelta)}"
        } else {
            "快退 −${formatClock(safeDelta)}"
        }
        centerControls.visibility = INVISIBLE
        seekPreviewCard.visibility = VISIBLE
        gestureFeedback.visibility = GONE
        if (!controlsVisible()) {
            visibility = VISIBLE
            animate().cancel()
            alpha = 1f
        }
    }

    fun hideSeekPreview() {
        seekPreviewCard.visibility = GONE
        centerControls.visibility = VISIBLE
        scheduleAutoHide()
    }

    fun showGestureFeedback(label: String, value: Int) {
        cancelAutoHide()
        feedbackLabel.text = label
        feedbackValue.text = "$value%"
        centerControls.visibility = INVISIBLE
        gestureFeedback.visibility = VISIBLE
        seekPreviewCard.visibility = GONE
        if (!controlsVisible()) {
            visibility = VISIBLE
            animate().cancel()
            alpha = 1f
        }
    }

    fun hideGestureFeedback() {
        gestureFeedback.visibility = GONE
        centerControls.visibility = VISIBLE
        scheduleAutoHide()
    }

    fun resetTransientUi() {
        seekPreviewCard.visibility = GONE
        gestureFeedback.visibility = GONE
        centerControls.visibility = VISIBLE
        centerControls.alpha = 1f
    }

    fun setResponseWaiting(waiting: Boolean) {
        centerControls.alpha = if (waiting) 0.45f else 1f
        btnReplay10.isEnabled = !waiting
        btnForward10.isEnabled = !waiting
        btnPlayPause.isEnabled = !waiting
    }

    /**
     * 进度条拖动期间如果收到远端 seek，远端位置优先。
     * 松手时不再把拖动开始时的旧目标写回房间。
     */
    fun cancelActiveScrub() {
        if (isScrubbing) cancelScrubOnRelease = true
    }

    fun currentRateLabel(): String = btnSpeed.text.toString()

    private fun updatePlayIcon() {
        btnPlayPause.setImageResource(if (isPlaying) R.drawable.ic_pause else R.drawable.ic_play)
        btnPlayPause.contentDescription = if (isPlaying) "暂停" else "播放"
    }

    private fun progressToPosition(progress: Int): Long {
        if (durationMs <= 0) return 0L
        return (durationMs * (progress.coerceIn(0, 1000) / 1000.0)).toLong()
    }

    private fun formatTime(ms: Long): String = formatClock(ms.coerceAtLeast(0L))

    private fun formatClock(rawMs: Long): String {
        val totalSeconds = (rawMs / 1000.0).roundToInt().coerceAtLeast(0)
        val seconds = totalSeconds % 60
        val minutesTotal = totalSeconds / 60
        val minutes = minutesTotal % 60
        val hours = minutesTotal / 60
        return if (hours > 0) {
            String.format(Locale.CHINA, "%d:%02d:%02d", hours, minutes, seconds)
        } else {
            String.format(Locale.CHINA, "%02d:%02d", minutes, seconds)
        }
    }

    override fun onDetachedFromWindow() {
        hideHandler.removeCallbacks(hideControlsRunnable)
        animate().cancel()
        super.onDetachedFromWindow()
    }

    private fun dp(value: Int): Int = (value * resources.displayMetrics.density).roundToInt()

    companion object {
        private const val AUTO_HIDE_MS = 3_000L
    }
}
