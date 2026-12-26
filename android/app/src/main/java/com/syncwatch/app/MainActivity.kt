package com.syncwatch.app

import android.Manifest
import android.annotation.SuppressLint
import android.app.Dialog
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.content.res.ColorStateList
import android.content.res.Configuration
import android.graphics.Color
import android.graphics.drawable.ColorDrawable
import android.media.AudioDeviceCallback
import android.media.AudioDeviceInfo
import android.media.AudioManager
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.provider.OpenableColumns
import android.provider.Settings
import android.view.Gravity
import android.view.View
import android.view.ViewGroup
import android.view.Window
import android.view.WindowManager
import android.view.inputmethod.InputMethodManager
import android.widget.Button
import android.widget.EditText
import android.widget.ImageButton
import android.widget.ImageView
import android.widget.LinearLayout
import android.widget.ProgressBar
import android.widget.ScrollView
import android.widget.TextView
import androidx.activity.OnBackPressedCallback
import androidx.activity.result.contract.ActivityResultContracts
import androidx.appcompat.app.AppCompatActivity
import androidx.core.content.ContextCompat
import androidx.core.content.FileProvider
import androidx.core.view.ViewCompat
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsCompat
import androidx.core.view.WindowInsetsControllerCompat
import androidx.media3.common.MediaItem
import androidx.media3.common.PlaybackException
import androidx.media3.common.Player
import androidx.media3.exoplayer.ExoPlayer
import androidx.media3.ui.PlayerView
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.lifecycleScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.util.Locale
import kotlin.math.abs
import kotlin.math.max
import kotlin.math.min
import kotlin.math.roundToInt
import kotlin.math.roundToLong

class MainActivity : AppCompatActivity(), SyncEngine.Listener, SyncEngine.PlayerAdapter,
    PlayerControlOverlay.Listener, PlayerGestureController.Listener {

    private enum class PlaybackLifecycle { NONE, NORMAL, BACKGROUND_LOCAL_PAUSE }

    private lateinit var joinScreen: ScrollView
    private lateinit var playerScreen: View
    private lateinit var homeCard: View

    // v1.0 首页两列容器（T10）：手机垂直堆叠 = v0.6.2 视觉；平板改 HORIZONTAL 并把表单列放前面
    private lateinit var homeRoot: LinearLayout
    private lateinit var homeBrandColumn: LinearLayout
    private lateinit var homeFormColumn: LinearLayout
    private lateinit var brandBadge: View
    private lateinit var brandTitle: TextView
    private lateinit var brandLatin: TextView
    private lateinit var brandTagline: TextView
    private lateinit var brandDivider: View
    private lateinit var brandServerText: TextView
    private lateinit var brandPrivacy: TextView
    private lateinit var homePrivacy: TextView
    private lateinit var tabCreate: TextView
    private lateinit var tabJoin: TextView
    private lateinit var etServer: EditText
    private lateinit var etName: EditText
    private lateinit var etRoom: EditText
    private lateinit var etPass: EditText
    private lateinit var roomFields: View
    private lateinit var tvRoomLabel: TextView
    private lateinit var btnTogglePassword: TextView
    private lateinit var passwordContainer: View
    private lateinit var advancedToggle: View
    private lateinit var advancedFields: View
    private lateinit var advancedChevron: ImageView
    private lateinit var btnExportLogHome: TextView
    private lateinit var fileCard: View
    private lateinit var fileText: TextView
    private lateinit var fileMeta: TextView
    private lateinit var fileAction: TextView
    private lateinit var formError: TextView
    private lateinit var btnJoin: Button

    private lateinit var videoStage: View
    private lateinit var playerView: PlayerView
    private lateinit var gestureLayer: View
    private lateinit var playerControl: PlayerControlOverlay
    private lateinit var bufferingIndicator: ProgressBar
    private lateinit var playerInfoPanel: ScrollView
    private lateinit var playerTitle: TextView
    private lateinit var statusText: TextView
    private lateinit var statusDot: View
    private lateinit var roomCodeText: TextView
    private lateinit var btnCopyRoom: ImageButton
    private lateinit var membersSummaryRow: View
    private lateinit var membersSummaryText: TextView
    private lateinit var membersChevron: ImageView
    private lateinit var panelMembersList: LinearLayout
    private lateinit var fileWarningText: TextView
    private lateinit var btnPortraitFullscreen: Button
    private lateinit var btnPanelSwitchVideo: Button
    private lateinit var btnDrawerSwitchVideo: TextView
    private lateinit var btnLeaveRoom: TextView
    private lateinit var panelServerText: TextView
    private lateinit var membersDrawer: View
    private lateinit var drawerScrim: View
    private lateinit var drawerPanel: View
    private lateinit var drawerSubtitle: TextView
    private lateinit var drawerMembersList: LinearLayout
    private lateinit var panelVerifyModeRow: View
    private lateinit var panelBtnVerifyStrict: TextView
    private lateinit var panelBtnVerifyLenient: TextView
    private lateinit var drawerVerifyModeRow: View
    private lateinit var drawerBtnVerifyStrict: TextView
    private lateinit var drawerBtnVerifyLenient: TextView
    private lateinit var drawerServerText: TextView
    private lateinit var btnExportLogDrawer: TextView
    private lateinit var btnCloseDrawer: ImageButton
    private lateinit var connectingOverlay: View
    private lateinit var connectingText: TextView
    private lateinit var lockOverlay: View
    private lateinit var lockHintPanel: View
    private lateinit var btnUnlock: ImageButton
    private lateinit var noticePill: TextView

    private lateinit var player: ExoPlayer
    private var playerInitialized = false
    private var gestureController: PlayerGestureController? = null
    private var engine: SyncEngine? = null
    private var voiceClient: VoiceClient? = null
    private var voiceEnabled = false
    private var voiceActive = false
    private var voiceConnecting = false
    private var micOn = false
    private var playbackLifecycle = PlaybackLifecycle.NONE
    private var roomConnected = false
    private var resumeChoicePending = false
    private var voiceUrl = ""
    private var voiceToken = ""
    private var hadHeadsetOutput = false
    private var voiceMuted = false
    private var voiceGainPct = VoiceCallControl.DEFAULT_PCT
    // issue #6 / #7：语音通话关掉再打开时恢复到这个音量（记忆值 <= 0 时回默认 100%）
    private var lastVoiceGainPct = VoiceCallControl.DEFAULT_PCT
    // issue #11：视频音量（ExoPlayer.volume 0–100%），与语音开关/通话音量完全独立
    private var videoVolumePct = VideoVolumeControl.DEFAULT_PCT

    private var fileUri: Uri? = null
    private var fileName = ""
    private var fileSize = 0L
    private var fileInfoSent = false
    // ---- Issue #18：片源 Quick Hash 缓存（选片后后台计算；播放器 READY 时若哈希未就绪先占位，就绪后补发） ----
    private var fileHash = ""
    private var hashPendingForUri: Uri? = null
    private var hashJob: Job? = null
    private var fileInfoAwaitingHash = false
    private val sentFileInfoKeys = mutableSetOf<String>()
    // 房间级片源校验状态（hello / members 下发）与成员片源一致性。
    private var verifyState = RoomVerifyState()
    // ---- Issue #16：房内换片（不离开房间、不断开语音） ----
    // pickingVideoInRoom=true 表示正在用系统文件选择器选新视频：这期间 onStop 不能做
    // "切后台本机暂停"（那会断开 LiveKit 语音并把房间同步挂起），回前台也不弹复位/跟随。
    private var pickingVideoInRoom = false
    // 本次房内选片发出的是 switchVideo（true）还是 fileInfo（false）：用户选片时按决策规则定下。
    private var pendingSwitchVideo = false
    // 本次房内选片尚未完成首次上报（不论 switchVideo 还是 align fileInfo，哈希/READY 就绪后都走 sendInRoomSwitchReport）。
    private var awaitingInRoomReport = false
    // 已把最近一次上报（switchVideo / fileInfo）连同时长发给服务端；false 且 hash 已就绪时由 READY 补报。
    private var switchInfoSent = false
    // 房内换片时 setMediaItem 之后的 seek→0 / buffering 回调不算用户本地 seek / 暂停（不回发 seek/pause）。
    private var pendingInRoomSwitch = false
    private var lastBuffering = false
    private var currentRoom = ""
    private var currentServer = ""
    private var pendingRequestedRoom = ""
    private var hasJoinedRoom = false
    private var isJoinMode = false
    private var isFullscreen = false
    private var isPlayerVisible = false
    private var isDrawerOpen = false
    private var membersExpanded = false

    /**
     * v1.0：是否平板。**全 Activity 唯一缓存**，只在 onCreate 与 onConfigurationChanged 里更新，
     * 其它地方一律读这个字段（不重复读 configuration，避免同一帧里算出两个值）。
     */
    private var isTablet = false

    /** applyPlayerLayout 的幂等标记：宽高未变就不重设 LayoutParams（防 layout 循环） */
    private var lastPlayerLayoutW = 0
    private var lastPlayerLayoutH = 0
    private var heartbeatStarted = false
    private var debugAutoplay = false
    private var members: List<MemberInfo> = emptyList()
    private var brightnessBeforePlayer = WindowManager.LayoutParams.BRIGHTNESS_OVERRIDE_NONE
    private var brightnessCaptured = false
    private lateinit var diagnostics: DiagnosticLog

    // 切后台时记录本机看到的位置，供回前台「复位」使用（跨进程存活）。
    private var leftAtPosition = -1.0

    private val mainHandler = Handler(Looper.getMainLooper())
    private val cfg by lazy { getSharedPreferences("cfg", Context.MODE_PRIVATE) }
    private val audioManager by lazy { getSystemService(Context.AUDIO_SERVICE) as AudioManager }

    private val progressTicker = object : Runnable {
        override fun run() {
            if (!playerInitialized || !isPlayerVisible) return
            val position = player.currentPosition.coerceAtLeast(0L)
            val duration = player.duration.coerceAtLeast(0L)
            playerControl.updateProgress(position, duration)
            mainHandler.postDelayed(this, 500L)
        }
    }

    private val noticeHide = Runnable {
        noticePill.animate().cancel()
        noticePill.animate().alpha(0f).setDuration(140L).withEndAction {
            noticePill.visibility = View.GONE
        }.start()
    }

    private val filePicker = registerForActivityResult(
        androidx.activity.result.contract.ActivityResultContracts.OpenDocument()
    ) { uri: Uri? ->
        uri ?: return@registerForActivityResult
        try {
            contentResolver.takePersistableUriPermission(uri, Intent.FLAG_GRANT_READ_URI_PERMISSION)
        } catch (_: Exception) {
        }
        fileUri = uri
        val meta = queryFileMeta(uri)
        fileName = meta.first
        fileSize = meta.second
        updateSelectedFileUi()
        clearFormError()
        // Issue #18：选片即开始后台算 Quick Hash，尽量在进房/READY 前就绪。
        startQuickHash(uri, meta.second)
    }

    /**
     * Issue #16：房内换片专用文件选择器（不离开房间、不断开语音）。
     *
     * 选完新视频后：
     *  1. 按 docs §13.5 决策（在替换本地状态之前用房间当前 verifyState / 成员判定）：
     *     - 自己 pending/mismatch 且参考是别人建的 → 只发 fileInfo 对齐已有参考；
     *     - 否则（自己 ok / 自己就是 refSwitcher / 房间无参考）→ 发 switchVideo。
     *  2. 本地 ExoPlayer 直接 setMediaItem 换片（不 release、不重建、不 leaveRoom、不 resetVoiceState）。
     *  3. 后台算 Quick Hash，就绪后发对应协议消息；duration 未知时先发 0，READY 后由
     *     [sendInRoomSwitchReport] 补发 fileInfo 让服务端更新 refDuration（docs §13.3）。
     */
    private val inRoomVideoPicker = registerForActivityResult(
        ActivityResultContracts.OpenDocument()
    ) { uri: Uri? ->
        pickingVideoInRoom = false
        if (uri == null) return@registerForActivityResult
        val pendingUri = uri
        try {
            contentResolver.takePersistableUriPermission(pendingUri, Intent.FLAG_GRANT_READ_URI_PERMISSION)
        } catch (_: Exception) {
        }
        val meta = queryFileMeta(pendingUri)
        // ★ 决策必须在替换本地状态之前做：此刻 verifyState / members 还是"房间换片前"的状态。
        val initiateSwitch = willInitiateRoomSwitch()
        // 换片：清掉上一部片的哈希/时长/上报状态（旧片的 duration 不能带到新片上）。
        hashJob?.cancel()
        fileInfoSent = false
        fileInfoAwaitingHash = false
        fileHash = ""
        hashPendingForUri = pendingUri
        pendingSwitchVideo = initiateSwitch
        awaitingInRoomReport = true
        switchInfoSent = false
        sentFileInfoKeys.clear()
        fileUri = pendingUri
        fileName = meta.first
        fileSize = meta.second
        updateSelectedFileUi()
        updatePlayerChrome()
        diagnostics.event(
            "player",
            "switch in-room initiate=${initiateSwitch} name=${fileName.ifBlank { "-" }} size=${fileSize} " +
                "voice=${voiceActive || voiceConnecting} room=$currentRoom"
        )
        // 同一个 ExoPlayer 直接换媒体：绝不 release / 不重建 / 不离开房间 / 不动语音。
        if (playerInitialized) {
            pendingInRoomSwitch = true
            player.playWhenReady = false
            player.setMediaItem(MediaItem.fromUri(pendingUri))
            player.prepare()
            player.seekTo(0L)
            updatePlaybackStateUi()
            bufferingIndicator.visibility = if (isPlayerVisible) View.VISIBLE else View.GONE
        }
        startQuickHash(pendingUri, meta.second)
        showNotice("正在切换视频「${fileName.ifBlank { "新视频" }}」…语音保持不断开")
    }

    private val micPermissionLauncher = registerForActivityResult(
        ActivityResultContracts.RequestPermission()
    ) { granted ->
        if (granted) {
            setMicEnabled(true)
        } else {
            showNotice("未授予麦克风权限，只能收听语音")
        }
        updateMicUi()
    }

    @SuppressLint("InlinedApi")
    private val headsetOutputTypes = setOf(
        AudioDeviceInfo.TYPE_WIRED_HEADSET,
        AudioDeviceInfo.TYPE_WIRED_HEADPHONES,
        AudioDeviceInfo.TYPE_BLUETOOTH_A2DP,
        AudioDeviceInfo.TYPE_BLUETOOTH_SCO,
        AudioDeviceInfo.TYPE_USB_HEADSET,
        AudioDeviceInfo.TYPE_HEARING_AID,
        AudioDeviceInfo.TYPE_BLE_HEADSET
    )

    private val audioDeviceCallback = object : AudioDeviceCallback() {
        override fun onAudioDevicesAdded(addedDevices: Array<AudioDeviceInfo>) =
            handleAudioDevicesChanged()

        override fun onAudioDevicesRemoved(removedDevices: Array<AudioDeviceInfo>) =
            handleAudioDevicesChanged()
    }

    private val voiceListener = object : VoiceClient.Listener {
        override fun onVoiceConnected() {
            voiceConnecting = false
            voiceActive = true
            updateMicUi()
            showNotice(if (hasHeadsetOutput()) "语音已连接" else "语音已连接（外放，已开回声消除）")
        }

        override fun onVoiceReconnecting() {
            showNotice("语音重连中…")
        }

        override fun onVoiceReconnected() {
            voiceConnecting = false
            voiceActive = true
            updateMicUi()
            showNotice("语音已恢复")
        }

        override fun onVoiceDisconnected(reason: String) {
            if (!voiceActive && !voiceConnecting) return
            voiceConnecting = false
            voiceActive = false
            micOn = false
            updateMicUi()
            showNotice("语音已断开")
        }

        override fun onRemoteAudioSubscribed(name: String) {
            showNotice("已听到 $name 的声音")
        }

        override fun onRemoteAudioUnsubscribed(name: String) {}

        override fun onVoiceError(message: String) {
            if (!voiceActive && !voiceConnecting) return
            voiceConnecting = false
            voiceActive = false
            micOn = false
            updateMicUi()
            showNotice("语音不可用：$message")
        }

        override fun onVoiceSubscriptionError(message: String) {
            showNotice(message)
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        // ★ 方向必须在 setContentView 之前下发，否则冷启动会先按默认竖屏量一次布局再转横屏，
        //   平板用户会看到"先竖后横"的闪变（P0-A1 判据①）。
        //   此刻 resources.configuration 已经可读，判定是安全的。
        isTablet = TabletUi.isTablet(this)
        TabletUi.applyOrientation(this, isTablet, false)
        setContentView(R.layout.activity_main)
        window.addFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
        window.statusBarColor = getColor(R.color.bg_page)
        window.navigationBarColor = getColor(R.color.bg_page)
        window.decorView.systemUiVisibility = View.SYSTEM_UI_FLAG_LAYOUT_STABLE

        diagnostics = DiagnosticLog(this)
        diagnostics.event(
            "app",
            "start version=${BuildConfig.VERSION_NAME} (${BuildConfig.VERSION_CODE}) " +
                "debug=${BuildConfig.DEBUG}"
        )
        bindViews()
        setupListeners()
        applyHomeLayout()

        isJoinMode = cfg.getString("mode", "create") == "join"
        applyModeUi(false)
        etServer.setText(cfg.getString("server", BuildConfig.DEFAULT_SERVER))
        etName.setText(cfg.getString("name", ""))
        etRoom.setText(cfg.getString("room", ""))
        val savedVoiceGain = cfg.getInt("voiceGainPct", VoiceCallControl.DEFAULT_PCT)
        applyVoiceGain(savedVoiceGain)
        // issue #11：视频音量跨进程记住；先回填滑杆，等 player 创建时再作用到 player.volume
        videoVolumePct = VideoVolumeControl.restorePct(
            cfg.getInt("videoVolumePct", VideoVolumeControl.DEFAULT_PCT)
        )
        playerControl.setVideoVolume(videoVolumePct)

        gestureController = PlayerGestureController(this, gestureLayer, this)
        playerControl.listener = this
        playerControl.setSpeed(1f)
        playerControl.setTabletMode(isTablet)
        // 旋转/折叠后 playerScreen 的尺寸变化不一定伴随 onConfigurationChanged（分屏拖动等），
        // 这里按宽或高真的变了补一次重排；applyPlayerLayout 内部已幂等。
        playerScreen.addOnLayoutChangeListener { _, l, t, r, b, ol, ot, or, ob ->
            if (isPlayerVisible && (r - l != or - ol || b - t != ob - ot)) {
                applyPlayerLayout()
            }
        }
        ViewCompat.setOnApplyWindowInsetsListener(videoStage) { _, insets ->
            val bars = insets.getInsets(WindowInsetsCompat.Type.systemBars())
            val cutout = insets.getInsets(WindowInsetsCompat.Type.displayCutout())
            val safeLeft = max(bars.left, cutout.left)
            val safeTop = max(bars.top, cutout.top)
            val safeRight = max(bars.right, cutout.right)
            val safeBottom = max(bars.bottom, cutout.bottom)
            if (isFullscreen) {
                playerControl.setSafeInsets(safeLeft, safeTop, safeRight, safeBottom)
            } else {
                playerControl.setSafeInsets(0, 0, 0, 0)
            }
            (lockHintPanel.layoutParams as ViewGroup.MarginLayoutParams).apply {
                marginStart = dp(18) + if (isFullscreen) safeLeft else 0
                lockHintPanel.layoutParams = this
            }
            insets
        }
        bindBackNavigation()
        audioManager.registerAudioDeviceCallback(audioDeviceCallback, mainHandler)
        hadHeadsetOutput = hasHeadsetOutput()
        updateHomeCardWidth()

        handleDebugIntent()
    }

    private fun bindViews() {
        joinScreen = findViewById(R.id.joinScreen)
        playerScreen = findViewById(R.id.playerScreen)
        homeCard = findViewById(R.id.homeCard)
        homeRoot = findViewById(R.id.homeRoot)
        homeBrandColumn = findViewById(R.id.homeBrandColumn)
        homeFormColumn = findViewById(R.id.homeFormColumn)
        brandBadge = findViewById(R.id.brandBadge)
        brandTitle = findViewById(R.id.brandTitle)
        brandLatin = findViewById(R.id.brandLatin)
        brandTagline = findViewById(R.id.brandTagline)
        brandDivider = findViewById(R.id.brandDivider)
        brandServerText = findViewById(R.id.brandServerText)
        brandPrivacy = findViewById(R.id.brandPrivacy)
        homePrivacy = findViewById(R.id.homePrivacy)
        tabCreate = findViewById(R.id.tabCreate)
        tabJoin = findViewById(R.id.tabJoin)
        etServer = findViewById(R.id.etServer)
        etName = findViewById(R.id.etName)
        etRoom = findViewById(R.id.etRoom)
        etPass = findViewById(R.id.etPass)
        roomFields = findViewById(R.id.roomFields)
        tvRoomLabel = findViewById(R.id.tvRoomLabel)
        btnTogglePassword = findViewById(R.id.btnTogglePassword)
        passwordContainer = findViewById(R.id.passwordContainer)
        advancedToggle = findViewById(R.id.advancedToggle)
        advancedFields = findViewById(R.id.advancedFields)
        advancedChevron = findViewById(R.id.advancedChevron)
        btnExportLogHome = findViewById(R.id.btnExportLogHome)
        fileCard = findViewById(R.id.fileCard)
        fileText = findViewById(R.id.fileText)
        fileMeta = findViewById(R.id.fileMeta)
        fileAction = findViewById(R.id.fileAction)
        formError = findViewById(R.id.formError)
        btnJoin = findViewById(R.id.btnJoin)

        videoStage = findViewById(R.id.videoStage)
        playerView = findViewById(R.id.playerView)
        gestureLayer = findViewById(R.id.gestureLayer)
        playerControl = findViewById(R.id.playerControl)
        bufferingIndicator = findViewById(R.id.bufferingIndicator)
        playerInfoPanel = findViewById(R.id.playerInfoPanel)
        playerTitle = findViewById(R.id.playerTitle)
        statusText = findViewById(R.id.statusText)
        statusDot = findViewById(R.id.statusDot)
        roomCodeText = findViewById(R.id.roomCodeText)
        btnCopyRoom = findViewById(R.id.btnCopyRoom)
        membersSummaryRow = findViewById(R.id.membersSummaryRow)
        membersSummaryText = findViewById(R.id.membersSummaryText)
        membersChevron = findViewById(R.id.membersChevron)
        panelMembersList = findViewById(R.id.panelMembersList)
        fileWarningText = findViewById(R.id.fileWarningText)
        btnPortraitFullscreen = findViewById(R.id.btnPortraitFullscreen)
        btnPanelSwitchVideo = findViewById(R.id.btnPanelSwitchVideo)
        btnDrawerSwitchVideo = findViewById(R.id.btnDrawerSwitchVideo)
        btnLeaveRoom = findViewById(R.id.btnLeaveRoom)
        panelServerText = findViewById(R.id.panelServerText)
        membersDrawer = findViewById(R.id.membersDrawer)
        drawerScrim = findViewById(R.id.drawerScrim)
        drawerPanel = findViewById(R.id.drawerPanel)
        drawerSubtitle = findViewById(R.id.drawerSubtitle)
        drawerMembersList = findViewById(R.id.drawerMembersList)
        panelVerifyModeRow = findViewById(R.id.panelVerifyModeRow)
        panelBtnVerifyStrict = findViewById(R.id.panelBtnVerifyStrict)
        panelBtnVerifyLenient = findViewById(R.id.panelBtnVerifyLenient)
        drawerVerifyModeRow = findViewById(R.id.drawerVerifyModeRow)
        drawerBtnVerifyStrict = findViewById(R.id.drawerBtnVerifyStrict)
        drawerBtnVerifyLenient = findViewById(R.id.drawerBtnVerifyLenient)
        drawerServerText = findViewById(R.id.drawerServerText)
        btnExportLogDrawer = findViewById(R.id.btnExportLogDrawer)
        btnCloseDrawer = findViewById(R.id.btnCloseDrawer)
        connectingOverlay = findViewById(R.id.connectingOverlay)
        connectingText = findViewById(R.id.connectingText)
        lockOverlay = findViewById(R.id.lockOverlay)
        lockHintPanel = findViewById(R.id.lockHintPanel)
        btnUnlock = findViewById(R.id.btnUnlock)
        noticePill = findViewById(R.id.noticePill)
    }

    private fun setupListeners() {
        tabCreate.setOnClickListener { setMode(false) }
        tabJoin.setOnClickListener { setMode(true) }
        fileCard.setOnClickListener { filePicker.launch(arrayOf("video/*")) }
        btnJoin.setOnClickListener { tryJoin() }
        btnTogglePassword.setOnClickListener { togglePasswordField() }
        advancedToggle.setOnClickListener { toggleAdvancedSettings() }
        btnExportLogHome.setOnClickListener { exportDiagnostics() }
        btnExportLogDrawer.setOnClickListener { exportDiagnostics() }
        btnPortraitFullscreen.setOnClickListener { setFullscreen(true) }
        // Issue #16：房内换片入口（竖屏 / 平板右栏 + 全屏抽屉），不离开房间、不断开语音。
        btnPanelSwitchVideo.setOnClickListener { launchInRoomVideoPicker() }
        btnDrawerSwitchVideo.setOnClickListener {
            closeMembersDrawer()
            launchInRoomVideoPicker()
        }
        btnLeaveRoom.setOnClickListener { confirmLeaveRoom() }
        btnUnlock.setOnClickListener { setLocked(false) }
        membersSummaryRow.setOnClickListener { toggleMembersExpanded() }
        btnCloseDrawer.setOnClickListener { closeMembersDrawer() }
        drawerScrim.setOnClickListener { closeMembersDrawer() }
        btnCopyRoom.setOnClickListener { copyRoomCode() }
        roomCodeText.setOnClickListener { copyRoomCode() }
        // Issue #18：校验模式切换（仅房主可操作，非房主点击给提示）。
        panelBtnVerifyStrict.setOnClickListener { requestVerifyMode("strict") }
        panelBtnVerifyLenient.setOnClickListener { requestVerifyMode("lenient") }
        drawerBtnVerifyStrict.setOnClickListener { requestVerifyMode("strict") }
        drawerBtnVerifyLenient.setOnClickListener { requestVerifyMode("lenient") }
        // 语音音量统一收口到播放控制条的音量弹层（与视频音量同一面板），抽屉不再保留旧滑杆。
    }

    private fun bindBackNavigation() {
        onBackPressedDispatcher.addCallback(this, object : OnBackPressedCallback(true) {
            override fun handleOnBackPressed() {
                when {
                    isDrawerOpen -> closeMembersDrawer()
                    !isPlayerVisible -> finish()
                    playerControl.isLocked() -> setLocked(false)
                    isFullscreen -> setFullscreen(false)
                    else -> confirmLeaveRoom()
                }
            }
        })
    }

    // ======================== 首页 ========================

    private fun setMode(join: Boolean) {
        if (isJoinMode == join) return
        isJoinMode = join
        cfg.edit().putString("mode", if (join) "join" else "create").apply()
        applyModeUi(true)
        clearFormError()
    }

    private fun applyModeUi(animate: Boolean) {
        if (animate) {
            homeCard.animate().cancel()
            homeCard.animate().alpha(0.72f).setDuration(80L).withEndAction {
                homeCard.animate().alpha(1f).setDuration(120L).start()
            }.start()
        }
        // Issue #17：创建 / 加入两个 Tab 都显示房间名输入（创建时选填，加入时必填），只切文案。
        roomFields.visibility = View.VISIBLE
        updateRoomFieldLabels()
        btnJoin.text = getString(if (isJoinMode) R.string.action_join else R.string.action_create_start)
        tabCreate.setBackgroundResource(
            if (isJoinMode) R.drawable.bg_segment_unselected else R.drawable.bg_segment_selected
        )
        tabJoin.setBackgroundResource(
            if (isJoinMode) R.drawable.bg_segment_selected else R.drawable.bg_segment_unselected
        )
        tabCreate.setTextColor(getColor(if (isJoinMode) R.color.text_secondary else R.color.text_primary))
        tabJoin.setTextColor(getColor(if (isJoinMode) R.color.text_primary else R.color.text_secondary))
        updatePasswordToggleLabel()
    }

    /** Issue #17：按模式切换房间名输入框的 label/hint。 */
    private fun updateRoomFieldLabels() {
        tvRoomLabel.setText(if (isJoinMode) R.string.label_room_join else R.string.label_room_create)
        etRoom.setHint(if (isJoinMode) R.string.hint_room_join else R.string.hint_room_create)
    }

    private fun togglePasswordField() {
        val show = passwordContainer.visibility != View.VISIBLE
        passwordContainer.visibility = if (show) View.VISIBLE else View.GONE
        if (!show) etPass.setText("")
        updatePasswordToggleLabel()
        if (show) etPass.requestFocus()
    }

    private fun updatePasswordToggleLabel() {
        val visible = passwordContainer.visibility == View.VISIBLE
        btnTogglePassword.text = when {
            isJoinMode && visible -> "隐藏密码输入"
            isJoinMode -> "房间有密码？"
            visible -> "取消设置房间密码"
            else -> "设置房间密码（可选）"
        }
    }

    private fun toggleAdvancedSettings() {
        val show = advancedFields.visibility != View.VISIBLE
        advancedFields.visibility = if (show) View.VISIBLE else View.GONE
        advancedChevron.animate().rotation(if (show) 180f else 0f).setDuration(160L).start()
    }

    private fun showFormError(message: String) {
        formError.text = message
        formError.visibility = View.VISIBLE
    }

    private fun clearFormError() {
        if (formError.visibility == View.VISIBLE) formError.visibility = View.GONE
    }

    private fun tryJoin() {
        clearFormError()
        val name = etName.text.toString().trim()
        if (name.isEmpty()) {
            showFormError("请先输入昵称，朋友会在成员列表里看到它")
            etName.requestFocus()
            return
        }
        val uri = fileUri
        if (uri == null) {
            showFormError("请先选择本地视频；房间里每个人都需要使用同一份片源")
            return
        }
        // Issue #17：自定义房间名（<= 6 个字符，中/英/数字）。
        // 创建模式选填（留空由服务端随机生成），加入模式必填；两者都用 RoomCodeValidator 校验。
        val roomRaw = etRoom.text.toString()
        val room = RoomCodeValidator.normalize(roomRaw)
        if (isJoinMode) {
            if (room.isEmpty()) {
                showFormError("请输入朋友发来的房间名")
                etRoom.requestFocus()
                return
            }
            if (!RoomCodeValidator.isValid(room)) {
                showFormError(RoomCodeValidator.LENGTH_RULE)
                etRoom.requestFocus()
                return
            }
        } else if (room.isNotEmpty() && !RoomCodeValidator.isValid(room)) {
            showFormError("自定义房间名不合法：${RoomCodeValidator.LENGTH_RULE}")
            etRoom.requestFocus()
            return
        }
        val action = if (isJoinMode) "join" else "create"
        val server = normalizeServer(etServer.text.toString())
        if (server.isEmpty()) {
            showFormError("服务器地址不能为空，可在高级设置中填写")
            advancedFields.visibility = View.VISIBLE
            advancedChevron.rotation = 180f
            etServer.requestFocus()
            return
        }

        // 落盘规范化后的房间名（输入框也回填，让用户看到实际使用的值）
        etRoom.setText(room)
        cfg.edit()
            .putString("server", server)
            .putString("name", name)
            .putString("room", room)
            .apply()
        diagnostics.setContext(room = room, nickname = name, server = server)

        currentServer = server
        currentRoom = ""
        pendingRequestedRoom = if (isJoinMode) room else ""
        hasJoinedRoom = false
        heartbeatStarted = false
        fileInfoSent = false
        fileInfoAwaitingHash = false
        // Issue #16：进房前清掉上一次会话（房内换片）残留的决策/上报状态。
        pendingSwitchVideo = false
        awaitingInRoomReport = false
        switchInfoSent = false
        pendingInRoomSwitch = false
        sentFileInfoKeys.clear()
        verifyState = RoomVerifyState()
        lastBuffering = false
        resetVoiceState()
        // Issue #18：若选片时的哈希计算尚未完成或失败，这里重新触发一次（同一 uri 且已有哈希则复用）。
        if (hashPendingForUri != uri && fileHash.isEmpty()) {
            startQuickHash(uri, fileSize)
        }

        hideKeyboard()
        setupPlayer(uri)
        updatePlayerChrome()
        isFullscreen = false
        playerControl.setFullscreen(false)
        setConnectionStatus("连接中", R.color.warning)
        updateRoomUi()
        connectingText.text = "正在加入房间…"
        connectingOverlay.visibility = View.VISIBLE
        joinScreen.visibility = View.GONE
        playerScreen.visibility = View.VISIBLE
        isPlayerVisible = true
        applyPlayerLayout()
        startProgressTicker()

        engine = SyncEngine(server, name, this, this, diagnostics).also {
            it.connect(room.ifBlank { null }, etPass.text.toString(), action)
        }
    }

    private fun normalizeServer(raw: String): String {
        var value = raw.trim()
            .removePrefix("ws://")
            .removePrefix("wss://")
            .removePrefix("http://")
            .removePrefix("https://")
            .trim()
        if (value.endsWith("/ws")) value = value.dropLast(3)
        return value.trimEnd('/')
    }

    private fun updateSelectedFileUi() {
        if (fileName.isBlank()) {
            fileText.text = getString(R.string.pick_video)
            fileMeta.text = getString(R.string.pick_video_hint)
            fileAction.text = "选择"
            return
        }
        fileText.text = fileName
        fileMeta.text = if (fileSize > 0) "${formatFileSize(fileSize)} · 已选择" else "已选择 · 点击可更换"
        fileAction.text = "更换"
    }

    /**
     * Issue #18：在 Dispatchers.IO 上计算片源 Quick Hash（与 server computeQuickHash 同算法）。
     * 结果写回 fileHash；若上报 fileInfo 时占位等待中，就绪后补发完整 fileInfo。
     * 读取失败（哈希为空）也照样补发，确保不会卡住上报。
     */
    private fun startQuickHash(uri: Uri, fallbackSize: Long) {
        fileHash = ""
        hashPendingForUri = uri
        hashJob?.cancel()
        val resolver = applicationContext.contentResolver
        hashJob = lifecycleScope.launch {
            val result = try {
                withContext(Dispatchers.IO) {
                    VideoQuickHash.compute(resolver, uri, fallbackSize)
                }
            } catch (e: Exception) {
                diagnostics.event("hash", "computed failed uri=${uri.scheme} err=${e.message ?: "unknown"}")
                null
            }
            if (fileUri != uri) return@launch
            if (hashPendingForUri == uri) hashPendingForUri = null
            if (result != null) {
                fileHash = result.first
                fileSize = result.second
                diagnostics.event("hash", "computed size=${result.second} hash=${result.first.take(12)}…")
                fileInfoAwaitingHash = true
                updateSelectedFileUi()
            } else {
                fileInfoAwaitingHash = true
                diagnostics.event("hash", "computed empty (fallback to empty hash)")
            }
            // Issue #16：房内换片选完新片 → 哈希就绪即按决策发 switchVideo / fileInfo
            // （此时 duration 可能还是 0：switchVideo 仍会发，READY 后再补 fileInfo 更新 refDuration）。
            if (awaitingInRoomReport || pendingSwitchVideo || (switchInfoSent && !fileInfoSent)) {
                sendInRoomSwitchReport()
                return@launch
            }
            sendFileInfoIfReady(forceResend = false)
        }
    }

    private fun fileInfoKey(name: String, size: Long, hash: String): String = "$name|$size|$hash"

    /** Issue #16：当前在房间里的 SyncEngine（未进房为 null）。 */
    private fun syncEngine(): SyncEngine? = engine

    /**
     * 上报 fileInfo：需要 duration（播放器 READY）与 hash 都就绪。
     * 若哈希仍在校验中，先不报，等 [startQuickHash] 回调后补发；哈希失败则用空哈希上报不阻塞。
     */
    private fun sendFileInfoIfReady(forceResend: Boolean) {
        val e = engine ?: return
        if (!playerInitialized) return
        val duration = player.duration / 1000.0
        if (duration <= 0.0) return
        val stillComputing = hashPendingForUri != null
        if (stillComputing && !fileInfoAwaitingHash) return
        val key = fileInfoKey(fileName, fileSize, fileHash)
        if (!forceResend && key in sentFileInfoKeys) return
        sentFileInfoKeys.add(key)
        fileInfoSent = true
        e.sendFileInfo(fileName, duration, fileSize, fileHash)
    }

    /**
     * Issue #16：房内换片的上报（不离开房间、不断开语音）。
     *  - 哈希未就绪 → 等 [startQuickHash] 回调再调；
     *  - 还没发过 → 按选片时的决策：pendingSwitchVideo=true 发 switchVideo（duration 可能为 0），
     *    否则发 fileInfo 对齐房间已有参考（pending/mismatch → ok/mismatch）；
     *  - 已发过但当时 duration 未知（或 hash 后到）且现在 duration>0 → 补发 fileInfo：
     *    switchVideo 发起者补报会更新房间参考的 refDuration/refHash（docs §13.3），不改变 refSwitcher。
     */
    private fun sendInRoomSwitchReport() {
        val e = engine
        if (e == null || !roomConnected) {
            // 断线重连后由 hello → replayFileInfoIfPending 用最近一次片源信息恢复，这里只保留状态。
            return
        }
        if (hashPendingForUri == fileUri) return
        val duration = if (playerInitialized) (player.duration / 1000.0).coerceAtLeast(0.0) else 0.0
        val durationReady = duration > 0.0 && !duration.isNaN() && !duration.isInfinite()
        val safeDuration = if (durationReady) duration else 0.0
        if (!switchInfoSent) {
            switchInfoSent = true
            awaitingInRoomReport = false
            if (pendingSwitchVideo) {
                pendingSwitchVideo = false
                e.sendSwitchVideo(fileName, safeDuration, fileSize, fileHash)
                if (durationReady) fileInfoSent = true
                diagnostics.event(
                    "player",
                    "send switchVideo name=$fileName dur=$safeDuration size=$fileSize hashLen=${fileHash.length}"
                )
                showNotice(getString(R.string.notice_video_switched_in_room, fileName.ifBlank { "新视频" }))
            } else {
                if (durationReady) fileInfoSent = true
                e.sendFileInfo(fileName, safeDuration, fileSize, fileHash)
                sentFileInfoKeys.add(fileInfoKey(fileName, fileSize, fileHash))
                diagnostics.event(
                    "player",
                    "send fileInfo(align) name=$fileName dur=$safeDuration size=$fileSize hashLen=${fileHash.length}"
                )
                showNotice(getString(R.string.notice_video_switched_aligned, fileName.ifBlank { "新视频" }))
            }
            return
        }
        // 已发过 switchVideo 但当时 duration 未知（或哈希后到）：READY / 哈希就绪后补报完整 fileInfo。
        val last = e.lastFileInfoReply() ?: return
        val missingDuration = last.duration <= 0.0 && durationReady
        val missingHash = last.fileHash != fileHash
        if (!missingDuration && !missingHash) return
        val dur = if (durationReady) safeDuration else last.duration
        fileInfoSent = true
        e.sendFileInfo(fileName, dur, fileSize, fileHash)
        sentFileInfoKeys.add(fileInfoKey(fileName, fileSize, fileHash))
        diagnostics.event(
            "player",
            "follow-up fileInfo name=$fileName dur=$dur size=$fileSize hashLen=${fileHash.length}"
        )
    }

    private fun requestVerifyMode(mode: String) {
        val myName = etName.text.toString().trim()
        val e = engine
        if (e == null || !roomConnected) {
            showNotice("连接房间后才能修改校验模式")
            return
        }
        if (verifyState.host != myName || myName.isEmpty()) {
            showNotice(getString(R.string.verify_mode_host_only_hint))
            return
        }
        if (verifyState.verifyMode == mode) return
        e.sendRoomConfig(mode)
    }

    /** 把房间级校验状态渲染到两个面板的切换条上（仅房主可点，非房主置灰）。 */
    private fun renderVerifyModeToggles() {
        val myName = etName.text.toString().trim()
        val isHost = verifyState.host.isNotEmpty() && verifyState.host == myName
        val lenient = verifyState.verifyMode == "lenient"
        fun style(strictBtn: TextView, lenientBtn: TextView) {
            strictBtn.background = ContextCompat.getDrawable(this, if (!lenient) R.drawable.bg_segment_selected else R.drawable.bg_segment_unselected)
            lenientBtn.background = ContextCompat.getDrawable(this, if (lenient) R.drawable.bg_segment_selected else R.drawable.bg_segment_unselected)
            strictBtn.setTextColor(getColor(if (!lenient) R.color.text_primary else R.color.text_secondary))
            lenientBtn.setTextColor(getColor(if (lenient) R.color.text_primary else R.color.text_secondary))
            strictBtn.isEnabled = isHost
            lenientBtn.isEnabled = isHost
            strictBtn.alpha = if (isHost) 1f else 0.55f
            lenientBtn.alpha = if (isHost) 1f else 0.55f
        }
        style(panelBtnVerifyStrict, panelBtnVerifyLenient)
        style(drawerBtnVerifyStrict, drawerBtnVerifyLenient)
        panelVerifyModeRow.visibility = if (roomConnected) View.VISIBLE else View.GONE
        drawerVerifyModeRow.visibility = if (roomConnected) View.VISIBLE else View.GONE
    }

    private fun queryFileMeta(uri: Uri): Pair<String, Long> {
        var name = uri.lastPathSegment ?: ""
        var size = 0L
        try {
            contentResolver.query(uri, null, null, null, null)?.use { cursor ->
                val nameIndex = cursor.getColumnIndex(OpenableColumns.DISPLAY_NAME)
                val sizeIndex = cursor.getColumnIndex(OpenableColumns.SIZE)
                if (cursor.moveToFirst()) {
                    if (nameIndex >= 0) name = cursor.getString(nameIndex) ?: name
                    if (sizeIndex >= 0) size = cursor.getLong(sizeIndex)
                }
            }
        } catch (_: Exception) {
        }
        return name to size
    }

    /**
     * 首页布局：手机原地不动（垂直堆叠 = v0.6.2 逐项一致），平板切成"左表单 / 右品牌区"。
     *
     * 为什么用运行时 LayoutParams 而不是 layout-sw600dp 变体：本次 Activity 声明了
     * configChanges，折叠屏展开/合上时**不会**重新 inflate，资源变体根本不生效；
     * 而 setContentView 重来会销毁播放器与语音连接。所以这里所有差异都用代码落地。
     *
     * 幂等：onCreate 与 onConfigurationChanged 都会调用。
     */
    private fun applyHomeLayout() {
        val tablet = isTablet

        // ---- 列顺序与方向 ----
        if (tablet) {
            // 平板：表单在左、品牌在右 → 表单列移到 index 0（removeView + addView 会保留子 View 状态）
            if (homeRoot.indexOfChild(homeFormColumn) != 0) {
                homeRoot.removeView(homeFormColumn)
                homeRoot.addView(homeFormColumn, 0)
            }
            homeRoot.orientation = LinearLayout.HORIZONTAL
            homeRoot.gravity = Gravity.CENTER_VERTICAL
        } else {
            if (homeRoot.indexOfChild(homeBrandColumn) != 0) {
                homeRoot.removeView(homeBrandColumn)
                homeRoot.addView(homeBrandColumn, 0)
            }
            homeRoot.orientation = LinearLayout.VERTICAL
            homeRoot.gravity = Gravity.NO_GRAVITY
        }

        val screenWidth = resources.displayMetrics.widthPixels
        val formWidth = min(
            resources.getDimensionPixelSize(R.dimen.home_card_max_width),
            (screenWidth * 0.55f).roundToInt()
        )

        // ---- 品牌列 ----
        homeBrandColumn.let { col ->
            val side = if (tablet) resources.getDimensionPixelSize(R.dimen.home_side_padding) else dp(20)
            col.setPadding(side, if (tablet) 0 else dp(36), side, if (tablet) dp(32) else 0)
            col.gravity = if (tablet) Gravity.CENTER else Gravity.CENTER_HORIZONTAL
            (col.layoutParams as LinearLayout.LayoutParams).apply {
                width = if (tablet) 0 else LinearLayout.LayoutParams.MATCH_PARENT
                weight = if (tablet) 1f else 0f
                col.layoutParams = this
            }
        }
        val badgeTarget =
            if (tablet) resources.getDimensionPixelSize(R.dimen.brand_icon_tablet) else dp(58)
        (brandBadge.layoutParams as LinearLayout.LayoutParams).apply {
            width = badgeTarget
            height = badgeTarget
            brandBadge.layoutParams = this
        }
        (brandBadge as android.view.ViewGroup).getChildAt(0)?.let { icon ->
            (icon.layoutParams as android.widget.FrameLayout.LayoutParams).apply {
                width = if (tablet) dp(40) else dp(28)
                height = if (tablet) dp(40) else dp(28)
                icon.layoutParams = this
            }
        }
        brandTitle.setTextSize(
            android.util.TypedValue.COMPLEX_UNIT_SP,
            if (tablet) resources.getDimension(R.dimen.brand_title_tablet) else 30f
        )
        brandTagline.setTextSize(
            android.util.TypedValue.COMPLEX_UNIT_SP,
            if (tablet) resources.getDimension(R.dimen.brand_tagline_tablet) else 13f
        )

        // ---- 表单列 ----
        homeFormColumn.let { col ->
            val side = if (tablet) dp(22) else dp(20)
            col.setPadding(side, 0, side, dp(32))
            col.gravity = if (tablet) Gravity.CENTER_VERTICAL else Gravity.CENTER_HORIZONTAL
            (col.layoutParams as LinearLayout.LayoutParams).apply {
                width = if (tablet) formWidth else LinearLayout.LayoutParams.MATCH_PARENT
                weight = if (tablet) 0f else 0f
                col.layoutParams = this
            }
        }

        // ---- 只在平板出现的三段 / 只在手机出现的隐私文案 ----
        val tabletOnly = if (tablet) View.VISIBLE else View.GONE
        brandDivider.visibility = tabletOnly
        brandServerText.visibility = tabletOnly
        brandPrivacy.visibility = tabletOnly
        homePrivacy.visibility = if (tablet) View.GONE else View.VISIBLE

        updateBrandServerText()
        updateHomeCardWidth()
    }

    /** 平板右栏的服务器地址：优先当前房间的地址，退回设置里填的地址。 */
    private fun updateBrandServerText() {
        if (!::brandServerText.isInitialized) return
        val value = currentServer.ifBlank { etServer.text.toString().trim() }
        brandServerText.text = if (value.isBlank()) "服务器 · 未配置" else "服务器 · $value"
    }

    private fun updateHomeCardWidth() {
        val screenWidth = resources.displayMetrics.widthPixels
        val maxWidth = resources.getDimensionPixelSize(R.dimen.home_card_max_width)
        val target = if (isTablet) {
            // 平板：表单列宽度再减去左右各 22dp 内边距
            val formWidth = min(maxWidth, (screenWidth * 0.55f).roundToInt())
            (formWidth - dp(44)).coerceAtLeast(dp(240))
        } else {
            // 手机：与 v0.6.2 完全一致的公式
            min(maxWidth, (screenWidth - dp(40)).coerceAtLeast(dp(240)))
        }
        val params = homeCard.layoutParams ?: return
        params.width = target
        homeCard.layoutParams = params
    }

    private fun hideKeyboard() {
        val imm = getSystemService(Context.INPUT_METHOD_SERVICE) as InputMethodManager
        imm.hideSoftInputFromWindow(etName.windowToken, 0)
    }

    // ======================== 播放器与连接 ========================

    @SuppressLint("UnsafeOptInUsageError")
    private fun setupPlayer(uri: Uri) {
        releasePlayer()
        diagnostics.event(
            "player",
            "prepare name=${fileName.ifBlank { "-" }} size=$fileSize uri=${uri.scheme ?: "-"}"
        )
        if (!brightnessCaptured) {
            brightnessBeforePlayer = window.attributes.screenBrightness
            brightnessCaptured = true
        }
        player = ExoPlayer.Builder(this).build()
        playerInitialized = true
        playerView.player = player
        // issue #11：新建/重建 ExoPlayer 时把持久化的视频音量作用上去
        player.volume = VideoVolumeControl.gain(videoVolumePct)
        player.setMediaItem(MediaItem.fromUri(uri))
        player.playWhenReady = false
        player.addListener(playerListener)
        player.prepare()
        playerControl.setSpeed(1f)
        playerControl.resetTransientUi()
        playerControl.setPlaybackState(false, true, 0L)
        bufferingIndicator.visibility = View.VISIBLE
    }

    private fun releasePlayer() {
        if (playerInitialized) {
            diagnostics.event(
                "player",
                "release pos=${currentPos()} duration=${player.duration.coerceAtLeast(0L) / 1000.0}"
            )
            runCatching { playerView.player = null }
            runCatching { player.release() }
        }
        playerInitialized = false
        bufferingIndicator.visibility = View.GONE
        lastBuffering = false
    }

    @SuppressLint("UnsafeOptInUsageError")
    private val playerListener = object : Player.Listener {
        override fun onIsPlayingChanged(isPlaying: Boolean) {
            if (!playerInitialized) return
            val e = engine
            if (isPlaying) {
                e?.onLocalPlay()
            } else if (!player.playWhenReady && !pendingInRoomSwitch) {
                // 房内换片时 playWhenReady=false 引起的"停止播放"不是用户点暂停：不上报 pause。
                // （dir=true 的 pause→play 转换也不会走到这里；远端 switchVideo 的归零由 SyncEngine 自己 suppress。）
                e?.onLocalPause()
            }
            updatePlaybackStateUi()
        }

        override fun onPlaybackStateChanged(playbackState: Int) {
            if (!playerInitialized) return
            val buffering = playbackState == Player.STATE_BUFFERING
            if (buffering != lastBuffering) {
                diagnostics.event("playback", "buffering=$buffering")
                lastBuffering = buffering
                bufferingIndicator.visibility = if (buffering && isPlayerVisible) View.VISIBLE else View.GONE
                // 换片瞬间 setMediaItem 的缓冲不算成员状态变化（别把缓冲广播给房间）。
                if (!pendingInRoomSwitch) engine?.onBufferingChanged(buffering)
                if (!buffering) updatePlaybackStateUi()
            }
            if (playbackState == Player.STATE_READY) {
                pendingInRoomSwitch = false
                engine?.onPlayerReady()
                if (player.duration > 0) {
                    // Issue #16：房内换片 READY 后按决策发 switchVideo / fileInfo（哈希未就绪则等哈希回调），
                    // 或在 duration=0 发出 switchVideo 后补发 fileInfo 更新 refDuration。
                    if (awaitingInRoomReport || switchInfoSent || pendingSwitchVideo) {
                        sendInRoomSwitchReport()
                    } else {
                        // Issue #18：携带 size / fileHash 上报；哈希仍在算时先挂起，就绪后补发。
                        sendFileInfoIfReady(forceResend = false)
                    }
                }
                updatePlaybackStateUi()
            }
        }

        override fun onPositionDiscontinuity(
            oldPosition: Player.PositionInfo,
            newPosition: Player.PositionInfo,
            reason: Int
        ) {
            if (reason == Player.DISCONTINUITY_REASON_SEEK) {
                diagnostics.event(
                    "playback",
                    "position discontinuity seek ${oldPosition.positionMs / 1000.0} -> " +
                        "${newPosition.positionMs / 1000.0}"
                )
                // 换片瞬间 seek→0 是本地动作，不是用户拖进度，不要上报 seek 把房间/对方拉走。
                // （远端 switchVideo 的暂停/归零由 SyncEngine 自己 suppress(800) + 直接调 player.seekTo，
                //   不经过这里；这里只挡本地 setMediaItem 之后的那一次 discontinuity。）
                if (!pendingInRoomSwitch) {
                    engine?.onLocalSeek(newPosition.positionMs / 1000.0)
                }
                if (playerInitialized) {
                    playerControl.updateProgress(
                        newPosition.positionMs,
                        player.duration.coerceAtLeast(0L)
                    )
                }
            }
        }

        override fun onPlaybackParametersChanged(playbackParameters: androidx.media3.common.PlaybackParameters) {
            playerControl.setSpeed(playbackParameters.speed)
        }

        override fun onPlayerError(error: PlaybackException) {
            if (!isPlayerVisible) return
            diagnostics.event(
                "playback",
                "player error ${error.errorCodeName}: ${error.message ?: "unknown"}"
            )
            bufferingIndicator.visibility = View.GONE
            playerControl.setPlaybackState(false, false, player.duration.coerceAtLeast(0L))
            showBlocker(
                "播放失败",
                "无法播放这个文件：${error.errorCodeName}\n\n" +
                    "该格式可能不受支持，建议换用 MP4 / H.264 编码；也请确认文件仍可被本应用读取。"
            )
        }
    }

    private fun updatePlaybackStateUi() {
        if (!playerInitialized) return
        val buffering = player.playbackState == Player.STATE_BUFFERING
        playerControl.setPlaybackState(
            player.isPlaying,
            buffering,
            player.duration.coerceAtLeast(0L)
        )
        playerControl.updateProgress(
            player.currentPosition.coerceAtLeast(0L),
            player.duration.coerceAtLeast(0L)
        )
        bufferingIndicator.visibility = if (buffering && isPlayerVisible) View.VISIBLE else View.GONE
    }

    private fun updatePlayerChrome() {
        val title = fileName.substringBeforeLast('.').ifBlank { "正在播放" }
        playerTitle.text = title
        playerControl.setTitle(title)
        playerControl.setRoomCode(currentRoom)
    }

    private fun updateRoomUi() {
        roomCodeText.text = currentRoom.ifBlank { "——————" }
        playerControl.setRoomCode(currentRoom)
        panelServerText.text = if (currentServer.isBlank()) "" else "服务器 · $currentServer"
        drawerServerText.text = panelServerText.text
        updateBrandServerText()
    }

    private fun startProgressTicker() {
        mainHandler.removeCallbacks(progressTicker)
        mainHandler.post(progressTicker)
    }

    private fun stopProgressTicker() {
        mainHandler.removeCallbacks(progressTicker)
    }

    private fun setConnectionStatus(text: String, colorRes: Int) {
        statusText.text = text
        statusDot.backgroundTintList = ColorStateList.valueOf(getColor(colorRes))
    }

    override fun onConnected(room: String, created: Boolean) {
        val reconnected = hasJoinedRoom && currentRoom == room
        currentRoom = room
        diagnostics.setContext(room = room)
        diagnostics.event(
            "session",
            "connected room=$room created=$created reconnected=$reconnected"
        )
        hasJoinedRoom = true
        roomConnected = true
        connectingOverlay.visibility = View.GONE
        updateRoomUi()
        setConnectionStatus("已连接", R.color.success)
        if (!heartbeatStarted) {
            heartbeatStarted = true
            engine?.startHeartbeat()
        }

        // Issue #17：服务端在 action=join 时绝不会自动建房（不存在会返回 joinError），
        // 这里的临时建房兜底只对旧客户端/自动重连（省略 action）生效。
        if (created && isJoinMode && pendingRequestedRoom.isNotBlank() && !reconnected) {
            showBlocker(
                "没有加入朋友的房间",
                "服务器上没有房间 ${pendingRequestedRoom}，已临时新建了同码空房 $room。\n\n" +
                    "继续留在这里会和朋友各看各的，请核对房间码后重新加入。"
            ) {
                leaveRoom()
            }
        } else if (reconnected) {
            showNotice("已重新连接房间 $room")
        } else if (created) {
            showNotice("已创建房间 $room，把房间码发给朋友吧")
        } else {
            showNotice("已加入房间 $room")
        }
        pendingRequestedRoom = ""
        if (isPlayerVisible && lifecycle.currentState.isAtLeast(Lifecycle.State.STARTED)) {
            refreshResumeChoice()
        }

        if (debugAutoplay) {
            playerControl.postDelayed({
                if (isPlayerVisible && playerInitialized && !player.isPlaying) {
                    player.play()
                }
            }, 2_500L)
        }
    }

    /**
     * Issue #17：服务端 joinError（如「房间已存在，请换一个房间名或改为加入房间」「房间不存在，请检查房间名是否正确」）。
     * 回到首页大厅并把原因展示在表单错误条里，避免停在连接中/播放页形成卡死状态。
     */
    override fun onJoinError(msg: String) {
        diagnostics.event("session", "join error: $msg")
        mainHandler.post {
            if (!isPlayerVisible) return@post
            leaveRoom()
            showFormError(msg)
        }
    }

    override fun onDisconnected() {
        diagnostics.event("signaling", "disconnected")
        roomConnected = false
        if (resumeChoicePending) {
            playerControl.setResumeChoice(true, resumeChoicePosition(), false)
        }
        setConnectionStatus("重连中", R.color.warning)
        if (!hasJoinedRoom) connectingText.text = "连接中断，正在重试…"
    }

    override fun onReconnecting(attempt: Int) {
        diagnostics.event("signaling", "reconnecting attempt=$attempt")
        setConnectionStatus("重连中 $attempt", R.color.warning)
        if (!hasJoinedRoom) connectingText.text = "连接中断，正在进行第 $attempt 次重连…"
    }

    override fun onMembers(members: List<MemberInfo>) {
        this.members = members
        renderMembers()
        renderFileMismatchBanner()
        renderVerifyModeToggles()
    }

    /**
     * Issue #18：hello / members 携带房主、校验模式、参考片源与成员一致性。
     * Issue #16：还携带片源世代 videoEpoch 与最近切换者 refSwitcher。
     * 这里只更新本地状态并刷新 UI；真正的拦截判定在 SyncEngine 内完成。
     */
    override fun onVerifyStateChanged(state: RoomVerifyState, members: List<MemberInfo>) {
        verifyState = state
        this.members = members
        renderVerifyModeToggles()
        renderFileMismatchBanner()
    }

    /**
     * Issue #16：其他成员发了 switchVideo（sync{reason:"switchVideo"}）。
     * SyncEngine 已把本地播放器暂停并归零、清掉待选的复位/跟随；WebSocket 与 LiveKit 语音都不动。
     * 这里立即提示 + 刷新横幅，引导用户选对应视频（选完只发 fileInfo 对齐）。
     */
    override fun onRemoteVideoSwitched(operator: String, file: String, videoEpoch: Int) {
        diagnostics.event("signaling", "remote video switched op=$operator file=$file epoch=$videoEpoch")
        if (playerInitialized) {
            player.playWhenReady = false
            updatePlaybackStateUi()
        }
        // 错误色提示（复用 notice pill 但用 error 色标出这是一次"必须处理"的房间变更）。
        showNoticePill(
            if (operator.isNotBlank()) "$operator 切换了新视频「${file.ifBlank { "新视频" }}」，请选择对应视频（语音保持不断开）"
            else "房间切换了新视频「${file.ifBlank { "新视频" }}」，请选择对应视频",
            getColor(R.color.error),
            4_000L
        )
        renderMembers()
        renderFileMismatchBanner()
    }

    /**
     * Issue #18：本机播放 / 跟随远端播放被片源校验拦截，或服务端自动暂停 / 拦截 play 时回调。
     * 强制暂停并明确提示；横幅由 [renderFileMismatchBanner] 持续展示。
     */
    override fun onFileMismatchBlocked(reason: String) {
        diagnostics.event("file", "blocked: $reason")
        if (playerInitialized && player.playWhenReady) {
            player.playWhenReady = false
        }
        updatePlaybackStateUi()
        renderFileMismatchBanner()
        showNoticePill(reason, getColor(R.color.error), 3_500L)
    }

    /** 顶部提示条（notice pill）：普通提示用默认文字色，错误/换片通知用错误色并多停留一会儿。 */
    private fun showNoticePill(text: String, color: Int, durationMs: Long) {
        mainHandler.removeCallbacks(noticeHide)
        noticePill.animate().cancel()
        noticePill.text = text
        noticePill.setTextColor(color)
        noticePill.visibility = View.VISIBLE
        noticePill.alpha = 0f
        noticePill.animate().alpha(1f).setDuration(120L).start()
        mainHandler.postDelayed(noticeHide, durationMs)
    }

    /** Issue #16：自己那一行是否"待选新片"（换片后房间 videoEpoch 已前进、本机还没对齐）。 */
    private fun isSelfPendingSwitch(): Boolean {
        val myName = syncEngine()?.selfName() ?: etName.text.toString().trim()
        if (myName.isEmpty()) return false
        val self = members.firstOrNull { it.name.trim() == myName } ?: return false
        return self.fileMatch.equals("pending", ignoreCase = true)
    }

    /** Issue #16：用户选好新片后发给房间的是 switchVideo（true）还是只发 fileInfo 对齐（false）。 */
    private fun willInitiateRoomSwitch(): Boolean {
        val e = engine
        if (e == null || !roomConnected) return true
        // 自己就是最近一次换片的发起者（尚未被刷新成 ok）→ 再次选片视为"发起换片"
        if (verifyState.refSwitcher.trim().isNotEmpty() && verifyState.refSwitcher.trim() == e.selfName().trim()) return true
        return e.shouldInitiateRoomSwitch()
    }

    /** Issue #18 / #16：片源不一致横幅（位于 PlayerControlOverlay 内、非全屏 / 全屏都始终可见）。 */
    private fun renderFileMismatchBanner() {
        if (!::playerControl.isInitialized) return
        val e = engine ?: return run {
            playerControl.setFileMismatchBanner(false)
        }
        if (!e.isPlayBlockedByFileMismatch()) {
            playerControl.setFileMismatchBanner(false)
            return
        }
        val bad = e.mismatchedMembers()
        val names = bad.joinToString("、") { m ->
            val tag = when (m.fileMatch) {
                "pending" -> "待校验"
                else -> "不一致"
            }
            "${m.name}($tag)"
        }
        val refName = verifyState.refFile.substringAfterLast('/').substringAfterLast('\\')
        // Issue #16：房间已被某成员 switchVideo（videoEpoch > 1）且自己还是 pending（待选新片）→
        // 优先明确告诉用户"谁换成了什么视频，请选对应视频（语音不断开）"，按钮变「选择匹配视频」。
        if (verifyState.videoEpoch > 1 && isSelfPendingSwitch()) {
            val switcher = verifyState.refSwitcher.trim()
            val title = if (switcher.isNotEmpty() && refName.isNotBlank()) {
                getString(R.string.file_switched_banner_format, switcher, refName)
            } else if (refName.isNotBlank()) {
                getString(R.string.file_switched_banner_fallback, refName)
            } else {
                getString(R.string.switch_video_switched_title)
            }
            val detail = buildString {
                append("校验模式：").append(verifyState.verifyModeLabel())
                if (names.isNotBlank()) append("\n").append(names)
            }
            playerControl.setFileMismatchBanner(
                true,
                title,
                detail,
                getString(R.string.file_mismatch_banner_pick_match)
            )
            return
        }
        val refPart = if (refName.isNotBlank()) {
            "参考片源：$refName"
        } else {
            "参考片源已建立"
        }
        val detail = buildString {
            append("校验模式：").append(verifyState.verifyModeLabel())
            append(" · ").append(refPart)
            if (names.isNotBlank()) append("\n").append(names)
        }
        playerControl.setFileMismatchBanner(
            true,
            getString(R.string.file_mismatch_banner_title),
            detail,
            getString(R.string.file_mismatch_banner_action)
        )
    }

    override fun onNotice(text: String) {
        showNotice(text.replace("@", " · "))
    }

    override fun onRemoteSeek(position: Double) {
        gestureController?.cancelSeekPreview()
        playerControl.cancelActiveScrub()
    }

    // ======================== PlayerAdapter ========================

    @SuppressLint("UnsafeOptInUsageError")
    override fun play(posSec: Double, rate: Float) {
        if (!playerInitialized) return
        player.playWhenReady = true
        player.playbackParameters = player.playbackParameters.withSpeed(rate)
        updatePlaybackStateUi()
    }

    @SuppressLint("UnsafeOptInUsageError")
    override fun pause(posSec: Double) {
        if (!playerInitialized) return
        player.playWhenReady = false
        updatePlaybackStateUi()
    }

    @SuppressLint("UnsafeOptInUsageError")
    override fun seekTo(posSec: Double) {
        if (!playerInitialized) return
        player.seekTo((posSec * 1000).roundToLong())
        updatePlaybackStateUi()
    }

    override fun currentPos(): Double =
        if (playerInitialized) player.currentPosition / 1000.0 else 0.0

    override fun currentRate(): Float =
        if (playerInitialized) player.playbackParameters.speed else 1f

    override fun isPlaying(): Boolean = playerInitialized && player.isPlaying

    override fun isBuffering(): Boolean =
        playerInitialized && player.playbackState == Player.STATE_BUFFERING

    override fun durationSec(): Double =
        if (playerInitialized) player.duration / 1000.0 else 0.0

    // ======================== 语音 ========================

    override fun onVoiceConfig(voiceUrl: String, voiceToken: String) {
        if (voiceUrl.isBlank() || voiceToken.isBlank()) return
        val firstConfig = !voiceEnabled
        voiceEnabled = true
        this.voiceUrl = voiceUrl
        this.voiceToken = voiceToken
        if (firstConfig) {
            playbackLifecycle = if (lifecycle.currentState.isAtLeast(Lifecycle.State.STARTED)) {
                PlaybackLifecycle.NORMAL
            } else {
                PlaybackLifecycle.BACKGROUND_LOCAL_PAUSE
            }
            playerControl.setVoiceVisible(true)
            updateMicUi()
        }
        if (lifecycle.currentState.isAtLeast(Lifecycle.State.STARTED)) {
            connectVoice()
        }
    }

    private fun connectVoice() {
        if (!voiceEnabled || voiceConnecting || voiceActive) return
        if (playbackLifecycle == PlaybackLifecycle.BACKGROUND_LOCAL_PAUSE) return
        voiceConnecting = true
        val client = voiceClient ?: VoiceClient(this, diagnostics).also { voiceClient = it }
        // 重连后沿用本机静音状态，避免恢复连接时对方声音突然外放。
        client.setRemoteAudioMuted(voiceMuted)
        client.setRemoteGain(voiceGainPct)
        client.connect(voiceUrl, voiceToken, voiceListener)
    }

    private fun applyVoiceGain(progress: Int) {
        voiceGainPct = VoiceCallControl.clampPct(progress)
        if (voiceGainPct > 0) lastVoiceGainPct = voiceGainPct
        voiceClient?.setRemoteGain(voiceGainPct)
        syncVoicePanelUi()
    }

    /** 把"开关 + 音量"的当前值推给控制条里的合并控件（issue #6 / #7）。 */
    private fun syncVoicePanelUi() {
        playerControl.setVoiceState(
            VoiceCallControl.isEnabled(voiceMuted, voiceGainPct),
            voiceGainPct
        )
    }

    /** 音量落盘（拖完滑杆/拨开关各调一次，避免每动 1% 写一次 SharedPreferences）。 */
    private fun persistVoiceGain() {
        cfg.edit().putInt("voiceGainPct", voiceGainPct).apply()
    }

    /**
     * 语音通话开关（issue #6：与通话音量滑杆合并成同一个控件）。
     *   - 关：本机静音对方语音（不动麦克风、不退房、不通知对方）；
     *   - 开：解除静音，音量为 0 时恢复到上次的音量。
     */
    private fun setVoiceCallEnabled(on: Boolean) {
        if (!voiceEnabled) return
        val nextPct = VoiceCallControl.pctAfterToggle(voiceGainPct, on, lastVoiceGainPct)
        voiceMuted = !on
        voiceClient?.setRemoteAudioMuted(voiceMuted)
        if (nextPct != voiceGainPct) {
            voiceGainPct = nextPct
            if (nextPct > 0) lastVoiceGainPct = nextPct
            voiceClient?.setRemoteGain(voiceGainPct)
            persistVoiceGain()
        }
        updateMicUi()
        showNotice(if (on) "语音通话已开启" else "语音通话已关闭")
    }

    private fun toggleVoiceMic() {
        if (!voiceEnabled) return
        if (micOn) {
            setMicEnabled(false)
            return
        }
        if (!voiceActive) {
            connectVoice()
            showNotice("正在连接语音，请稍候")
            return
        }
        if (ContextCompat.checkSelfPermission(this, Manifest.permission.RECORD_AUDIO) !=
            PackageManager.PERMISSION_GRANTED
        ) {
            micPermissionLauncher.launch(Manifest.permission.RECORD_AUDIO)
            return
        }
        setMicEnabled(true)
    }

    private fun setMicEnabled(enabled: Boolean) {
        if (enabled && !voiceActive) {
            updateMicUi()
            return
        }
        val client = voiceClient
        if (client == null) {
            micOn = false
            updateMicUi()
            return
        }
        client.setMicrophoneEnabled(enabled) { ok, error ->
            micOn = ok && enabled
            if (!ok) {
                showNotice("麦克风不可用：${error ?: "未知错误"}")
            } else if (enabled && !hasHeadsetOutput()) {
                // 外放通话依赖 LiveKit/WebRTC 的回声消除；提醒用户必要时戴耳机。
                showNotice("麦克风已开（外放，若对方听到回声请戴耳机）")
            }
            updateMicUi()
        }
    }

    private fun toggleVoiceMute() {
        if (!voiceEnabled) return
        // issue #6：控制条上的快捷静音与语音面板里的开关必须是同一份状态，统一从这里改
        val enabled = VoiceCallControl.isEnabled(voiceMuted, voiceGainPct)
        setVoiceCallEnabled(!enabled)
    }

    private fun updateMicUi() {
        playerControl.setVoiceVisible(voiceEnabled)
        playerControl.setMicOn(micOn)
        playerControl.setRemoteMuted(voiceMuted)
        syncVoicePanelUi()
    }

    private fun hasHeadsetOutput(): Boolean = try {
        audioManager.getDevices(AudioManager.GET_DEVICES_OUTPUTS)
            .any { it.type in headsetOutputTypes }
    } catch (_: Exception) {
        false
    }

    private fun handleAudioDevicesChanged() {
        val hasHeadset = hasHeadsetOutput()
        if (hasHeadset == hadHeadsetOutput) return
        hadHeadsetOutput = hasHeadset
        if (!voiceActive && !voiceConnecting) return
        // LiveKit 的 AudioSwitch 会自己切到耳机/外放，这里只提示，不中断通话。
        showNotice(if (hasHeadset) "已切换到耳机" else "已切换到外放，继续通话")
    }

    private fun disableMicOnFocusLoss() {
        if (voiceEnabled && micOn) {
            setMicEnabled(false)
            showNotice("失去前台焦点，已关闭麦克风")
        }
    }

    private fun enterBackgroundLocalPause() {
        if (playbackLifecycle == PlaybackLifecycle.BACKGROUND_LOCAL_PAUSE) return
        playbackLifecycle = PlaybackLifecycle.BACKGROUND_LOCAL_PAUSE
        // 记下切出前看到的位置：进程被杀也能在回前台时提示/复位。
        if (playerInitialized) {
            val pos = player.currentPosition.coerceAtLeast(0L) / 1000.0
            leftAtPosition = pos
            cfg.edit()
                .putLong("leftAtPosMs", (pos * 1000).toLong())
                .putString("leftAtRoom", currentRoom)
                .apply()
        }
        engine?.setSyncSuspended(true)
        engine?.notifyLocalPaused()
        micOn = false
        updateMicUi()
        if (voiceEnabled) {
            voiceClient?.disconnect()
            voiceActive = false
            voiceConnecting = false
        }
        if (playerInitialized && player.playWhenReady) player.pause()
    }

    private fun enterForegroundAlign() {
        if (playbackLifecycle != PlaybackLifecycle.BACKGROUND_LOCAL_PAUSE) return
        playbackLifecycle = PlaybackLifecycle.NORMAL
        val awaiting = savedResumePosition() >= 0.0
        engine?.setAwaitingResumeChoice(awaiting)
        engine?.setSyncSuspended(false)
        // 有切出位置时先让用户选择，避免用旧快照外推出的位置误判“超出片长”。
        if (!awaiting) engine?.applySnapshotNow()
        connectVoice()
        refreshResumeChoice()
    }

    private fun resetVoiceState() {
        voiceClient?.setRemoteAudioMuted(false)
        voiceClient?.disconnect()
        voiceClient = null
        voiceEnabled = false
        voiceActive = false
        voiceConnecting = false
        micOn = false
        voiceMuted = false
        playbackLifecycle = PlaybackLifecycle.NONE
        voiceUrl = ""
        voiceToken = ""
        playerControl.setVoiceVisible(false)
        playerControl.setMicOn(false)
        playerControl.setRemoteMuted(false)
        playerControl.setVoiceState(false, voiceGainPct)
    }

    // ======================== 控制层回调 ========================

    override fun onBack() {
        if (isFullscreen) setFullscreen(false) else confirmLeaveRoom()
    }

    override fun onTogglePlay() {
        if (resumeChoicePending) {
            showNotice("请先选择复位或跟随")
            return
        }
        if (!playerInitialized) return
        if (player.playWhenReady) {
            player.pause()
        } else {
            // Issue #18：有成员片源不一致 / 待校验时拦截起播（保持暂停并提示，不发 play）。
            val engine = this.engine
            if (engine != null && engine.isPlayBlockedByFileMismatch()) {
                val reason = engine.playBlockReason() ?: getString(R.string.file_mismatch_banner_title)
                if (player.isPlaying) player.pause()
                updatePlaybackStateUi()
                renderFileMismatchBanner()
                onFileMismatchBlocked(reason)
                mainHandler.post { renderMembers() }
                return
            }
            if (player.playbackState == Player.STATE_ENDED) player.seekTo(0L)
            player.play()
        }
        updatePlaybackStateUi()
    }

    /**
     * Issue #16：横幅上的「更换片源 / 选择匹配视频」与顶栏「切换视频」。
     * 房内换片：不离开房间、不断开语音，直接打开房内文件选择器（pickingVideoInRoom=true 期间
     * onStop 不会做切后台本机暂停，WS 与 LiveKit 语音全程不断）。
     */
    override fun onChangeFile() {
        launchInRoomVideoPicker()
    }

    /** Issue #16：顶栏「切换视频」按钮（全屏 / 非全屏都可用）。 */
    override fun onSwitchVideo() {
        launchInRoomVideoPicker()
    }

    /** 打开房内换片用的系统文件选择器（OpenDocument，video 类型）。 */
    private fun launchInRoomVideoPicker() {
        if (pickingVideoInRoom) return
        diagnostics.event(
            "player",
            "open in-room video picker room=$currentRoom voice=${voiceActive || voiceConnecting} " +
                "lifecycle=$playbackLifecycle"
        )
        pickingVideoInRoom = true
        try {
            inRoomVideoPicker.launch(arrayOf("video/*"))
        } catch (e: Exception) {
            pickingVideoInRoom = false
            diagnostics.event("player", "in-room video picker failed: ${e.message ?: "unknown"}")
            showNotice("无法打开文件选择器，请稍后重试")
        }
    }

    override fun onSeekRelative(deltaSeconds: Int) {
        if (resumeChoicePending) return
        if (!playerInitialized) return
        val duration = player.duration
        if (duration <= 0) return
        val target = (player.currentPosition + deltaSeconds * 1000L).coerceIn(0L, duration)
        player.seekTo(target)
        playerControl.updateProgress(target, duration)
        playerControl.revealControls()
    }

    override fun onSeekBarStart() {
        gestureController?.cancelCurrentGesture()
        playerControl.hideSeekPreview()
    }

    override fun onSeekBarPreview(positionMs: Long) {
        // 进度条自身已经展示时间，这里不重复盖中央预览。
    }

    override fun onSeekBarCommit(positionMs: Long) {
        if (resumeChoicePending) return
        if (!playerInitialized) return
        val duration = player.duration
        if (duration > 0) {
            player.seekTo(positionMs.coerceIn(0L, duration))
            playerControl.updateProgress(positionMs, duration)
        }
    }

    override fun onToggleFullscreen() {
        setFullscreen(!isFullscreen)
    }

    override fun onToggleLock() {
        setLocked(!playerControl.isLocked())
    }

    override fun onOpenMembers() {
        openMembersDrawer()
    }

    override fun onCopyRoom() {
        copyRoomCode()
    }

    override fun onSpeed() {
        showSpeedDialog()
    }

    override fun onToggleVoiceMic() {
        toggleVoiceMic()
    }

    override fun onToggleVoiceEnabled(on: Boolean) {
        setVoiceCallEnabled(on)
    }

    override fun onVoiceVolumeChange(pct: Int) {
        if (!voiceEnabled) return
        applyVoiceGain(pct)
        // 合并控件的开关与滑杆共用一份状态：把音量滑到 0 就等于关掉语音
        if (voiceMuted && voiceGainPct > 0) {
            voiceMuted = false
            voiceClient?.setRemoteAudioMuted(false)
        }
        syncVoicePanelUi()
    }

    /** issue #11：视频音量 0–100%，只动 ExoPlayer.volume，不动语音增益与系统媒体音量。 */
    override fun onVideoVolumeChanged(pct: Int) {
        videoVolumePct = VideoVolumeControl.clampPct(pct)
        if (playerInitialized) {
            player.volume = VideoVolumeControl.gain(videoVolumePct)
        }
        cfg.edit().putInt("videoVolumePct", videoVolumePct).apply()
    }

    override fun onToggleVoiceMute() {
        toggleVoiceMute()
    }

    // ======================== 画面手势回调 ========================

    override fun isFullscreen(): Boolean = isFullscreen

    override fun currentPositionMs(): Long =
        if (playerInitialized) player.currentPosition.coerceAtLeast(0L) else 0L

    override fun durationMs(): Long =
        if (playerInitialized) player.duration.coerceAtLeast(0L) else 0L

    override fun currentBrightness(): Float {
        val windowValue = window.attributes.screenBrightness
        if (windowValue >= 0f) return windowValue.coerceIn(0f, 1f)
        return try {
            Settings.System.getInt(
                contentResolver,
                Settings.System.SCREEN_BRIGHTNESS,
                128
            ).coerceIn(0, 255) / 255f
        } catch (_: Exception) {
            0.5f
        }
    }

    override fun currentVolume(): Float {
        val maxVolume = audioManager.getStreamMaxVolume(AudioManager.STREAM_MUSIC)
        if (maxVolume <= 0) return 0f
        return audioManager.getStreamVolume(AudioManager.STREAM_MUSIC).toFloat() / maxVolume
    }

    override fun onSingleTap() {
        if (!playerControl.isLocked()) playerControl.toggleControls()
    }

    override fun onDoubleTap() {
        if (!playerControl.isLocked()) onTogglePlay()
    }

    override fun onSeekPreview(targetMs: Long, deltaMs: Long) {
        if (!playerInitialized) return
        playerControl.showSeekPreview(
            targetMs,
            player.duration.coerceAtLeast(0L),
            deltaMs
        )
    }

    override fun onSeekCommit(targetMs: Long) {
        if (resumeChoicePending) return
        if (!playerInitialized) return
        val duration = player.duration
        if (duration <= 0) {
            playerControl.hideSeekPreview()
            return
        }
        player.seekTo(targetMs.coerceIn(0L, duration))
        playerControl.hideSeekPreview()
        playerControl.updateProgress(targetMs.coerceIn(0L, duration), duration)
    }

    override fun onSeekCancel() {
        playerControl.hideSeekPreview()
    }

    override fun onBrightnessChanged(value: Float) {
        val safe = value.coerceIn(0.01f, 1f)
        val params = window.attributes
        params.screenBrightness = safe
        window.attributes = params
        playerControl.showGestureFeedback("亮度", (safe * 100).roundToInt())
    }

    override fun onVolumeChanged(value: Float) {
        val maxVolume = audioManager.getStreamMaxVolume(AudioManager.STREAM_MUSIC)
        if (maxVolume > 0) {
            val target = (value.coerceIn(0f, 1f) * maxVolume).roundToInt()
            audioManager.setStreamVolume(AudioManager.STREAM_MUSIC, target, 0)
            playerControl.showGestureFeedback(
                "音量",
                (target.toFloat() / maxVolume * 100).roundToInt()
            )
        }
    }

    override fun onGestureFinished(wasSeeking: Boolean) {
        if (wasSeeking) {
            playerControl.hideSeekPreview()
        } else {
            mainHandler.postDelayed({ playerControl.hideGestureFeedback() }, 650L)
        }
    }

    // ======================== 全屏、锁定、面板 ========================

    private fun setFullscreen(fullscreen: Boolean) {
        if (!isPlayerVisible) return
        isFullscreen = fullscreen
        membersDrawer.visibility = View.GONE
        isDrawerOpen = false
        playerControl.setPanelOpen(false)
        playerControl.setFullscreen(fullscreen)
        // v1.0：方向统一走 TabletUi（平板恒 SENSOR_LANDSCAPE，手机保持 v0.6.2 的横/竖切换）
        TabletUi.applyOrientation(this, isTablet, fullscreen)
        lastPlayerLayoutW = 0 // 全屏进出尺寸会变（或同尺寸但要重排），清掉幂等标记
        lastPlayerLayoutH = 0
        applySystemBars(fullscreen)
        if (!fullscreen) playerControl.setSafeInsets(0, 0, 0, 0)
        ViewCompat.requestApplyInsets(videoStage)
        playerInfoPanel.visibility = if (fullscreen) View.GONE else View.VISIBLE
        playerControl.revealControls()
        // 全屏进出会改变 info 面板可见性，成员区可见性随之收敛（平板全屏时成员区随右栏一起 GONE）
        applyTabletChrome()
        playerScreen.post { applyPlayerLayout() }
    }

    private fun applySystemBars(fullscreen: Boolean) {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) {
            val attrs = window.attributes
            attrs.layoutInDisplayCutoutMode = if (fullscreen) {
                WindowManager.LayoutParams.LAYOUT_IN_DISPLAY_CUTOUT_MODE_SHORT_EDGES
            } else {
                WindowManager.LayoutParams.LAYOUT_IN_DISPLAY_CUTOUT_MODE_DEFAULT
            }
            window.attributes = attrs
        }
        val controller = WindowCompat.getInsetsController(window, window.decorView)
        if (fullscreen) {
            WindowCompat.setDecorFitsSystemWindows(window, false)
            controller.systemBarsBehavior =
                WindowInsetsControllerCompat.BEHAVIOR_SHOW_TRANSIENT_BARS_BY_SWIPE
            controller.hide(WindowInsetsCompat.Type.systemBars())
        } else {
            controller.show(WindowInsetsCompat.Type.systemBars())
            WindowCompat.setDecorFitsSystemWindows(window, true)
            window.decorView.systemUiVisibility = View.SYSTEM_UI_FLAG_LAYOUT_STABLE
        }
        window.statusBarColor = getColor(R.color.bg_page)
        window.navigationBarColor = if (fullscreen) getColor(R.color.black) else getColor(R.color.bg_page)
        ViewCompat.requestApplyInsets(window.decorView)
    }

    private fun applyPlayerLayout() {
        if (!isPlayerVisible) return
        val width = playerScreen.width
        val height = playerScreen.height
        if (width <= 0 || height <= 0) {
            playerScreen.post { applyPlayerLayout() }
            return
        }
        // 幂等保护：旋转/折叠后 onConfigurationChanged 与 layout listener 可能都来一次，
        // 尺寸没变就不再重设 LayoutParams（否则 requestLayout → onLayoutChange → 再 requestLayout 会打转）。
        if (width == lastPlayerLayoutW && height == lastPlayerLayoutH) return
        lastPlayerLayoutW = width
        lastPlayerLayoutH = height

        val stageParams = videoStage.layoutParams as android.widget.FrameLayout.LayoutParams
        val infoParams = playerInfoPanel.layoutParams as android.widget.FrameLayout.LayoutParams

        if (isFullscreen) {
            stageParams.width = android.widget.FrameLayout.LayoutParams.MATCH_PARENT
            stageParams.height = android.widget.FrameLayout.LayoutParams.MATCH_PARENT
            stageParams.leftMargin = 0
            stageParams.topMargin = 0
            playerInfoPanel.visibility = View.GONE
        } else {
            playerInfoPanel.visibility = View.VISIBLE
            if (isTablet) {
                // 平板：右栏固定 340dp（P0-A3）；窄机身（600–700dp）时退回 300dp，保证视频区 ≥320dp
                var side = resources.getDimensionPixelSize(R.dimen.player_side_width)
                if (width - side < dp(TabletUi.VIDEO_STAGE_MIN_WIDTH_DP)) {
                    side = dp(TabletUi.VIDEO_STAGE_NARROW_SIDE_DP)
                }
                val stageWidth = (width - side).coerceAtLeast(dp(240))
                stageParams.width = stageWidth
                stageParams.height = android.widget.FrameLayout.LayoutParams.MATCH_PARENT
                stageParams.leftMargin = 0
                stageParams.topMargin = 0
                infoParams.width = width - stageWidth
                infoParams.height = android.widget.FrameLayout.LayoutParams.MATCH_PARENT
                infoParams.leftMargin = stageWidth
                infoParams.topMargin = 0
                // 右栏内层容器的左右内边距按 §5.2 收到 16dp（原 18dp 在平板上偏宽）
                playerInfoPanel.getChildAt(0)?.setPadding(dp(16), dp(16), dp(16), dp(20))
            } else {
                val videoHeight = min((width * 9f / 16f).roundToInt(), (height * 0.58f).roundToInt())
                stageParams.width = android.widget.FrameLayout.LayoutParams.MATCH_PARENT
                stageParams.height = videoHeight
                stageParams.leftMargin = 0
                stageParams.topMargin = 0
                infoParams.width = android.widget.FrameLayout.LayoutParams.MATCH_PARENT
                infoParams.height = android.widget.FrameLayout.LayoutParams.MATCH_PARENT
                infoParams.leftMargin = 0
                infoParams.topMargin = videoHeight
            }
        }
        videoStage.layoutParams = stageParams
        playerInfoPanel.layoutParams = infoParams
        updateDrawerWidth(width)
    }

    private fun updateDrawerWidth(screenWidth: Int) {
        val params = drawerPanel.layoutParams
        params.width = min(dp(360), (screenWidth * 0.88f).roundToInt())
        drawerPanel.layoutParams = params
    }

    private fun setLocked(locked: Boolean) {
        playerControl.setLocked(locked)
        lockOverlay.visibility = if (locked) View.VISIBLE else View.GONE
        gestureController?.cancelCurrentGesture()
        closeMembersDrawer()
        if (!locked) {
            playerControl.revealControls()
        }
    }

    private fun openMembersDrawer() {
        // 平板永远没有成员按钮与抽屉（P0-A4）：右栏里成员常列，抽屉是手机的全屏专属
        if (isTablet) return
        if (!isPlayerVisible || isDrawerOpen) return
        isDrawerOpen = true
        playerControl.setPanelOpen(true)
        updateDrawerWidth(playerScreen.width.coerceAtLeast(dp(320)))
        renderMembers()
        renderVerifyModeToggles()
        membersDrawer.visibility = View.VISIBLE
        membersDrawer.alpha = 0f
        drawerPanel.translationX = dp(36).toFloat()
        membersDrawer.animate().alpha(1f).setDuration(140L).start()
        drawerPanel.animate().translationX(0f).setDuration(190L).start()
    }

    private fun closeMembersDrawer() {
        if (!isDrawerOpen) {
            membersDrawer.visibility = View.GONE
            return
        }
        isDrawerOpen = false
        playerControl.setPanelOpen(false)
        drawerPanel.animate().translationX(dp(36).toFloat()).setDuration(140L).start()
        membersDrawer.animate().alpha(0f).setDuration(140L).withEndAction {
            if (!isDrawerOpen) membersDrawer.visibility = View.GONE
        }.start()
    }

    private fun toggleMembersExpanded() {
        if (isTablet) return // 平板成员列表常展开，见 applyTabletChrome()
        membersExpanded = !membersExpanded
        panelMembersList.visibility = if (membersExpanded) View.VISIBLE else View.GONE
        membersChevron.animate()
            .rotation(if (membersExpanded) 180f else 0f)
            .setDuration(150L)
            .start()
    }

    /**
     * 平板播放页的成员区**唯一写入口**（P0-A4）：成员列表常展开、摘要行不可点、chevron 隐藏。
     * 由 setFullscreen()、renderMembers() 之后、onConfigurationChanged() 调用；
     * 其它地方（openMembersDrawer/toggleMembersExpanded）只做早退，不写这些可见性。
     */
    private fun applyTabletChrome() {
        if (isTablet) {
            membersExpanded = true
            panelMembersList.visibility = View.VISIBLE
            membersChevron.visibility = View.GONE
            membersSummaryRow.isClickable = false
            membersSummaryRow.isFocusable = false
        } else {
            membersChevron.visibility = View.VISIBLE
            membersSummaryRow.isClickable = true
            membersSummaryRow.isFocusable = true
            panelMembersList.visibility = if (membersExpanded) View.VISIBLE else View.GONE
            membersChevron.rotation = if (membersExpanded) 180f else 0f
        }
    }

    // ======================== 成员与房间信息 ========================

    private fun renderMembers() {
        val online = members.size
        val buffering = members.count { it.state == "buffering" }
        val summary = when {
            online == 0 -> "在线成员"
            online == 1 -> "1 人在线 · 等待朋友加入"
            buffering > 0 -> "$online 人在线 · $buffering 人缓冲中"
            else -> "$online 人在线 · 全员就绪"
        }
        membersSummaryText.text = summary
        drawerSubtitle.text = summary

        panelMembersList.removeAllViews()
        drawerMembersList.removeAllViews()
        members.forEach { member ->
            panelMembersList.addView(buildMemberRow(member))
            drawerMembersList.addView(buildMemberRow(member))
        }

        // Issue #18：房间级换源判定（有参考片源时，任一成员不是 ok 就提示 + 横幅）；
        // 另保留旧版"时长差异"提示（无参考片源时的兼容提示）。
        val blocked = engine?.isPlayBlockedByFileMismatch() == true
        val durations = members.map { it.duration }.filter { it > 0.0 }
        if (blocked) {
            val bad = engine?.mismatchedMembers().orEmpty()
            val parts = bad.joinToString("、") { m ->
                val tag = when (m.fileMatch) {
                    "pending" -> "待校验"
                    else -> "不一致"
                }
                "${m.name}($tag)"
            }
            val refLine = if (verifyState.refFile.isNotBlank()) "参考片源：${verifyState.refFile}" else "参考片源已建立"
            fileWarningText.text = "片源校验未通过，已暂停播放（当前模式：${verifyState.verifyModeLabel()}）\n" +
                "$refLine\n$parts"
            fileWarningText.visibility = View.VISIBLE
        } else if (durations.size >= 2 && (durations.max() - durations.min()) > 2.0) {
            val detail = members
                .filter { it.duration > 0.0 }
                .joinToString(" · ") { "${it.name} ${formatDurationSeconds(it.duration)}" }
            fileWarningText.text = "片源时长不一致，进度会越看越偏：\n$detail"
            fileWarningText.visibility = View.VISIBLE
        } else {
            fileWarningText.visibility = View.GONE
        }
        renderFileMismatchBanner()
        renderVerifyModeToggles()
        applyTabletChrome()
    }

    /**
     * Issue #18：成员行 = 状态点 + 房主徽标 + 昵称（你）+ 片源文件名 + 一致性（✓ 一致 / ✗ 不一致 / … 待校验）+ 时长。
     * 面板与全屏抽屉共用同一实现。
     */
    private fun buildMemberRow(member: MemberInfo): View {
        val myName = etName.text.toString().trim()
        val row = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = android.view.Gravity.CENTER_VERTICAL
            setPadding(dp(12), dp(10), dp(12), dp(10))
            background = ContextCompat.getDrawable(this@MainActivity, R.drawable.bg_input)
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            ).apply { bottomMargin = dp(6) }
        }
        val dot = View(this).apply {
            layoutParams = LinearLayout.LayoutParams(dp(7), dp(7))
            background = ContextCompat.getDrawable(this@MainActivity, R.drawable.dot_connected)
            backgroundTintList = ColorStateList.valueOf(getColor(stateColor(member.state)))
        }
        row.addView(dot)

        val host = member.isHost || (verifyState.host.isNotEmpty() && verifyState.host == member.name)
        if (host) {
            val badge = TextView(this).apply {
                text = getString(R.string.verify_host_badge)
                setTextColor(getColor(R.color.brand_light))
                textSize = 10f
                setBackgroundResource(R.drawable.bg_pill)
                setPadding(dp(6), dp(2), dp(6), dp(2))
                layoutParams = LinearLayout.LayoutParams(
                    LinearLayout.LayoutParams.WRAP_CONTENT,
                    LinearLayout.LayoutParams.WRAP_CONTENT
                ).apply { marginStart = dp(8) }
            }
            row.addView(badge)
        }

        val name = TextView(this).apply {
            text = member.name + if (member.name == myName) "（你）" else ""
            setTextColor(getColor(R.color.text_primary))
            textSize = 15f
            maxLines = 1
            ellipsize = android.text.TextUtils.TruncateAt.END
            layoutParams = LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f)
                .apply { marginStart = dp(10) }
        }
        row.addView(name)

        // Issue #18：片源文件名与一致性状态（有参考片源后才展示一致性）。
        val match = member.fileMatch
        val showMatch = match.isNotEmpty() && (verifyState.hasReference() || engine?.hasReferenceFile() == true)
        if (member.file.isNotBlank() || showMatch) {
            val meta = member.file.substringAfterLast('/').substringAfterLast('\\')
            val metaParts = ArrayList<String>()
            if (meta.isNotBlank()) metaParts.add(meta)
            if (showMatch) {
                metaParts.add(
                    when (match) {
                        "ok" -> getString(R.string.verify_match_ok)
                        "mismatch" -> getString(R.string.verify_match_mismatch)
                        else -> getString(R.string.verify_match_pending)
                    }
                )
            }
            val metaView = TextView(this).apply {
                text = metaParts.joinToString(" · ")
                setTextColor(
                    getColor(
                        when {
                            !showMatch -> R.color.text_hint
                            match == "ok" -> R.color.success
                            match == "mismatch" -> R.color.error
                            else -> R.color.warning
                        }
                    )
                )
                textSize = 11f
                maxLines = 1
                ellipsize = android.text.TextUtils.TruncateAt.END
                layoutParams = LinearLayout.LayoutParams(dp(110), LinearLayout.LayoutParams.WRAP_CONTENT)
                    .apply { marginEnd = dp(8) }
            }
            row.addView(metaView)
        }

        if (member.duration > 0.0) {
            val duration = TextView(this).apply {
                text = formatDurationSeconds(member.duration)
                setTextColor(getColor(R.color.text_hint))
                textSize = 11f
                layoutParams = LinearLayout.LayoutParams(
                    LinearLayout.LayoutParams.WRAP_CONTENT,
                    LinearLayout.LayoutParams.WRAP_CONTENT
                ).apply { marginEnd = dp(10) }
            }
            row.addView(duration)
        }

        val state = TextView(this).apply {
            text = stateCn(member.state)
            setTextColor(getColor(stateColor(member.state)))
            textSize = 12f
        }
        row.addView(state)
        return row
    }

    private fun stateColor(state: String): Int = when (state) {
        "playing" -> R.color.success
        "buffering" -> R.color.warning
        else -> R.color.text_secondary
    }

    private fun stateCn(state: String): String = when (state) {
        "playing" -> "播放中"
        "buffering" -> "缓冲中"
        else -> "暂停"
    }

    private fun copyRoomCode() {
        if (currentRoom.isBlank()) return
        val clipboard = getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
        clipboard.setPrimaryClip(ClipData.newPlainText("room", currentRoom))
        showNotice("房间码 $currentRoom 已复制")
    }

    private fun formatDurationSeconds(seconds: Double): String =
        formatDuration((seconds * 1000).roundToLong())

    private fun formatDuration(ms: Long): String {
        val totalSeconds = (ms / 1000.0).roundToInt().coerceAtLeast(0)
        val sec = totalSeconds % 60
        val totalMinutes = totalSeconds / 60
        val minute = totalMinutes % 60
        val hour = totalMinutes / 60
        return if (hour > 0) {
            String.format(Locale.CHINA, "%d:%02d:%02d", hour, minute, sec)
        } else {
            String.format(Locale.CHINA, "%02d:%02d", minute, sec)
        }
    }

    // ======================== 速度、离开与对话框 ========================

    private fun showSpeedDialog() {
        if (!playerInitialized) return
        val labels = arrayOf("0.5×", "0.75×", "1.0×", "1.25×", "1.5×", "2.0×")
        val rates = floatArrayOf(0.5f, 0.75f, 1f, 1.25f, 1.5f, 2f)
        val current = player.playbackParameters.speed
        val checked = rates.indexOfFirst { abs(it - current) < 0.01f }.coerceAtLeast(2)

        val dialog = Dialog(this)
        val container = createDialogContainer()
        container.addView(createDialogTitle("播放倍速"))

        val options = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            ).apply { topMargin = dp(12) }
        }
        labels.forEachIndexed { index, label ->
            val selected = index == checked
            val row = TextView(this).apply {
                text = if (selected) "✓   $label" else "      $label"
                setTextColor(getColor(if (selected) R.color.brand_light else R.color.text_primary))
                textSize = 15f
                gravity = Gravity.CENTER_VERTICAL
                setPadding(dp(12), 0, dp(12), 0)
                background = ContextCompat.getDrawable(this@MainActivity, R.drawable.bg_dialog_action)
                isClickable = true
                isFocusable = true
                layoutParams = LinearLayout.LayoutParams(
                    LinearLayout.LayoutParams.MATCH_PARENT,
                    dp(48)
                )
                setOnClickListener {
                    dialog.dismiss()
                    applyPlaybackSpeed(rates[index])
                }
            }
            options.addView(row)
        }
        container.addView(options)

        val actions = createDialogActionsRow()
        actions.addView(createDialogAction("取消", R.color.text_secondary) { dialog.dismiss() })
        container.addView(actions)

        dialog.setContentView(container)
        configureDialogWindow(dialog, cancelable = true)
        dialog.show()
    }

    private fun dialogRoot(): LinearLayout = LinearLayout(this).apply {
        orientation = LinearLayout.VERTICAL
        background = ContextCompat.getDrawable(this@MainActivity, R.drawable.bg_dialog)
        setPadding(dp(22), dp(22), dp(22), dp(16))
    }

    private fun createDialogContainer(): LinearLayout = dialogRoot()

    private fun createDialogTitle(title: String): TextView = TextView(this).apply {
        text = title
        setTextColor(getColor(R.color.text_primary))
        textSize = 20f
        setTypeface(typeface, android.graphics.Typeface.BOLD)
    }

    private fun createDialogMessage(message: String): TextView = TextView(this).apply {
        text = message
        setTextColor(getColor(R.color.text_secondary))
        textSize = 14f
        setLineSpacing(dp(3).toFloat(), 1f)
        layoutParams = LinearLayout.LayoutParams(
            LinearLayout.LayoutParams.MATCH_PARENT,
            LinearLayout.LayoutParams.WRAP_CONTENT
        ).apply { topMargin = dp(10) }
    }

    private fun createDialogActionsRow(): LinearLayout = LinearLayout(this).apply {
        orientation = LinearLayout.HORIZONTAL
        gravity = Gravity.END
        layoutParams = LinearLayout.LayoutParams(
            LinearLayout.LayoutParams.MATCH_PARENT,
            LinearLayout.LayoutParams.WRAP_CONTENT
        ).apply { topMargin = dp(20) }
    }

    private fun createDialogAction(
        text: String,
        colorRes: Int,
        onClick: () -> Unit
    ): TextView = TextView(this).apply {
        this.text = text
        setTextColor(getColor(colorRes))
        textSize = 14f
        setTypeface(typeface, android.graphics.Typeface.BOLD)
        gravity = Gravity.CENTER
        setPadding(dp(16), 0, dp(16), 0)
        minHeight = dp(44)
        minWidth = dp(56)
        background = ContextCompat.getDrawable(this@MainActivity, R.drawable.bg_dialog_action)
        isClickable = true
        isFocusable = true
        setOnClickListener { onClick() }
    }

    private fun configureDialogWindow(dialog: Dialog, cancelable: Boolean) {
        dialog.setCancelable(cancelable)
        dialog.setCanceledOnTouchOutside(cancelable)
        dialog.window?.apply {
            setBackgroundDrawable(ColorDrawable(Color.TRANSPARENT))
            addFlags(WindowManager.LayoutParams.FLAG_DIM_BEHIND)
            setDimAmount(0.72f)
        }
        dialog.setOnShowListener {
            val width = min(dp(430), resources.displayMetrics.widthPixels - dp(48))
            dialog.window?.setLayout(width, ViewGroup.LayoutParams.WRAP_CONTENT)
        }
    }

    @SuppressLint("UnsafeOptInUsageError")
    private fun applyPlaybackSpeed(rate: Float) {
        if (!playerInitialized) return
        player.playbackParameters = player.playbackParameters.withSpeed(rate)
        playerControl.setSpeed(rate)
        if (player.isPlaying) {
            engine?.onLocalRateChanged(rate)
        } else {
            showNotice("已设置 ${String.format(Locale.CHINA, "%.1f", rate)}×，继续播放后同步")
        }
    }

    private fun confirmLeaveRoom() {
        if (!isPlayerVisible) return
        showSyncDialog(
            title = "离开房间？",
            message = "离开后将断开与当前房间的同步。你的本地视频不会被上传或删除。",
            positiveText = "离开房间",
            negativeText = "继续观看",
            positiveColorRes = R.color.error,
            onPositive = { leaveRoom() }
        )
    }

    private fun exportDiagnostics() {
        val meta = DiagnosticLog.ExportMeta(
            room = currentRoom,
            nickname = etName.text.toString().trim(),
            server = currentServer.ifBlank { normalizeServer(etServer.text.toString()) }
        )
        diagnostics.export(meta)
            .onSuccess { file ->
                diagnostics.event("export", "exported ${file.name} bytes=${file.length()}")
                try {
                    val uri = FileProvider.getUriForFile(
                        this,
                        "$packageName.fileprovider",
                        file
                    )
                    val intent = Intent(Intent.ACTION_SEND).apply {
                        type = "text/plain"
                        putExtra(Intent.EXTRA_STREAM, uri)
                        putExtra(Intent.EXTRA_SUBJECT, "SyncWatch 诊断日志")
                        clipData = ClipData.newRawUri("diagnostics", uri)
                        addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
                    }
                    startActivity(Intent.createChooser(intent, "发送诊断日志"))
                } catch (e: Exception) {
                    diagnostics.event("export", "share failed: ${e.message ?: "unknown"}")
                    showBlocker(
                        "无法打开分享面板",
                        "日志已保留在本机，请稍后重试。\n${e.message ?: ""}".trim()
                    )
                }
            }
            .onFailure { e ->
                diagnostics.event("export", "failed: ${e.message ?: "unknown"}")
                showBlocker("导出诊断日志失败", e.message ?: "未知错误")
            }
    }

    private fun leaveRoom(restoreOrientation: Boolean = true) {
        if (!isPlayerVisible) return
        diagnostics.event(
            "session",
            "leave room=$currentRoom; voice=$voiceEnabled mic=$micOn"
        )
        stopProgressTicker()
        closeMembersDrawer()
        gestureController?.cancelCurrentGesture()
        playerControl.setPanelOpen(false)
        diagnostics.setContext(room = "")
        playerControl.setLocked(false)
        playerControl.resetTransientUi()
        playerControl.setFileMismatchBanner(false)
        verifyState = RoomVerifyState()
        members = emptyList()
        hashJob?.cancel()
        // Issue #16：离房时把房内换片的临时状态一并清掉。
        pickingVideoInRoom = false
        pendingSwitchVideo = false
        awaitingInRoomReport = false
        switchInfoSent = false
        pendingInRoomSwitch = false
        lockOverlay.visibility = View.GONE
        membersDrawer.visibility = View.GONE
        isDrawerOpen = false

        engine?.close()
        engine = null
        resetVoiceState()
        releasePlayer()
        currentRoom = ""
        roomConnected = false
        pendingRequestedRoom = ""
        hasJoinedRoom = false
        heartbeatStarted = false
        fileInfoSent = false
        clearResumeChoice()
        isPlayerVisible = false
        isFullscreen = false
        playerControl.setFullscreen(false)
        playerScreen.visibility = View.GONE
        joinScreen.visibility = View.VISIBLE
        connectingOverlay.visibility = View.GONE
        mainHandler.removeCallbacks(noticeHide)
        noticePill.visibility = View.GONE

        if (restoreOrientation) {
            // v1.0：离房回首页的方向也走 TabletUi —— 平板退出播放页必须仍是横屏，
            // v0.6.2 这里写死 PORTRAIT，是"平板离房就竖过来"的真 bug。
            TabletUi.applyOrientation(this, isTablet, false)
        }
        applySystemBars(false)
        if (brightnessCaptured) {
            val params = window.attributes
            params.screenBrightness = brightnessBeforePlayer
            window.attributes = params
            brightnessCaptured = false
        }
        updateRoomUi()
        updateHomeCardWidth()
    }

    private fun showBlocker(title: String, message: String, onDismiss: (() -> Unit)? = null) {
        showSyncDialog(
            title = title,
            message = message,
            positiveText = "知道了",
            cancelable = false,
            onPositive = onDismiss
        )
    }

    private fun savedResumePosition(): Double = if (leftAtPosition >= 0.0) {
        leftAtPosition
    } else {
        cfg.getLong("leftAtPosMs", -1L).let { if (it < 0) -1.0 else it / 1000.0 }
    }

    private fun resumeChoicePosition(): String {
        val saved = savedResumePosition()
        return if (saved < 0.0) "--:--" else formatDurationSeconds(saved)
    }

    private fun refreshResumeChoice() {
        val saved = savedResumePosition()
        if (saved < 0.0) {
            resumeChoicePending = false
            engine?.setAwaitingResumeChoice(false)
            playerControl.setResumeChoice(false)
            return
        }
        val savedRoom = cfg.getString("leftAtRoom", "").orEmpty()
        if (roomConnected && savedRoom.isNotBlank() && currentRoom.isNotBlank() && savedRoom != currentRoom) {
            clearResumeChoice()
            engine?.applySnapshotNow()
            showNotice("房间已变化，未使用上次的切出位置")
            return
        }
        val needsChoice = if (roomConnected) engine?.needsResumeChoice(saved) else null
        if (needsChoice == false) {
            clearResumeChoice()
            engine?.applySnapshotNow()
            showNotice("房间仍暂停在切出位置，按播放继续")
            return
        }
        resumeChoicePending = true
        engine?.setAwaitingResumeChoice(true)
        if (playerControl.isLocked()) setLocked(false)
        playerControl.setResumeChoice(true, formatDurationSeconds(saved), roomConnected && needsChoice != null)
    }

    private fun clearResumeChoice() {
        resumeChoicePending = false
        leftAtPosition = -1.0
        engine?.setAwaitingResumeChoice(false)
        cfg.edit().remove("leftAtPosMs").remove("leftAtRoom").apply()
        playerControl.setResumeChoice(false)
    }

    private fun selectResumeChoice(resetRoom: Boolean) {
        if (!resumeChoicePending) return
        val saved = savedResumePosition()
        if (saved < 0.0) {
            clearResumeChoice()
            return
        }
        if (!roomConnected || engine?.needsResumeChoice(saved) == null) {
            showNotice("房间连接恢复后才能选择")
            refreshResumeChoice()
            return
        }
        if (resetRoom) engine?.resetRoomTo(saved) else engine?.followRoomNow()
        clearResumeChoice()
    }

    override fun onResumeReset() {
        selectResumeChoice(resetRoom = true)
    }

    override fun onResumeFollow() {
        selectResumeChoice(resetRoom = false)
    }

    private fun showSyncDialog(
        title: String,
        message: String? = null,
        positiveText: String = "知道了",
        negativeText: String? = null,
        positiveColorRes: Int = R.color.brand_light,
        cancelable: Boolean = true,
        onNegative: (() -> Unit)? = null,
        onPositive: (() -> Unit)? = null
    ) {
        val dialog = Dialog(this)
        val container = createDialogContainer()
        container.addView(createDialogTitle(title))
        if (!message.isNullOrBlank()) container.addView(createDialogMessage(message))

        val actions = createDialogActionsRow()
        if (negativeText != null) {
            actions.addView(createDialogAction(negativeText, R.color.text_secondary) {
                dialog.dismiss()
                onNegative?.invoke()
            })
        }
        actions.addView(createDialogAction(positiveText, positiveColorRes) {
            dialog.dismiss()
            onPositive?.invoke()
        })
        container.addView(actions)

        dialog.setContentView(container)
        configureDialogWindow(dialog, cancelable)
        dialog.show()
    }

    private fun showNotice(text: String) {
        if (text.isBlank()) return
        diagnostics.event("notice", text)
        showNoticePill(text, getColor(R.color.text_primary), 2_200L)
    }

    // ======================== 生命周期与调试入口 ========================

    private fun handleDebugIntent() {
        if (!BuildConfig.DEBUG) return
        val video = intent?.getStringExtra("video") ?: return
        val f = if (video.startsWith("/")) java.io.File(video) else java.io.File(filesDir, video)
        if (!f.exists()) {
            showFormError("调试视频不存在：${f.absolutePath}")
            return
        }
        intent?.getStringExtra("server")?.takeIf { it.isNotBlank() }?.let { etServer.setText(it) }
        intent?.getStringExtra("name")?.takeIf { it.isNotBlank() }?.let { etName.setText(it) }
        intent?.getStringExtra("room")?.takeIf { it.isNotBlank() }?.let {
            etRoom.setText(it)
            if (!isJoinMode) {
                isJoinMode = true
                applyModeUi(false)
            }
        }
        fileUri = Uri.fromFile(f)
        fileName = f.name
        fileSize = f.length()
        updateSelectedFileUi()
        startQuickHash(Uri.fromFile(f), fileSize)
        debugAutoplay = intent?.getBooleanExtra("autoplay", false) == true
        if (intent?.getBooleanExtra("autojoin", false) == true) {
            fileCard.post { tryJoin() }
        }
    }

    override fun onNewIntent(intent: Intent?) {
        super.onNewIntent(intent)
        setIntent(intent)
        // 只有调试用的“带视频参数”启动才是重载片源；普通点击图标回前台不能退房。
        if (intent?.getStringExtra("video").isNullOrBlank()) return
        if (isPlayerVisible) leaveRoom()
        handleDebugIntent()
    }

    override fun onConfigurationChanged(newConfig: Configuration) {
        super.onConfigurationChanged(newConfig)
        // v1.0：折叠屏展开/合上、系统分屏、外接显示器都会走到这里（configChanges 已补
        // smallestScreenSize|screenLayout，所以 Activity 不重建、播放器与语音连接都保留）。
        // 顺序很重要：先重算 isTablet，再一次性下发方向，最后按新尺寸重排页面。
        isTablet = TabletUi.isTablet(this)
        TabletUi.applyOrientation(this, isTablet, isFullscreen)
        applyHomeLayout()
        playerControl.setTabletMode(isTablet)
        applyTabletChrome()
        updateHomeCardWidth()
        if (isPlayerVisible) {
            lastPlayerLayoutW = 0
            lastPlayerLayoutH = 0
            playerScreen.post { applyPlayerLayout() }
            applySystemBars(isFullscreen)
        }
    }

    override fun onWindowFocusChanged(hasFocus: Boolean) {
        super.onWindowFocusChanged(hasFocus)
        if (hasFocus && isPlayerVisible && isFullscreen) {
            applySystemBars(true)
        }
    }

    override fun onStart() {
        super.onStart()
        diagnostics.event("lifecycle", "onStart; multiWindow=$isInMultiWindowMode picking=$pickingVideoInRoom")
        // Issue #16：从系统文件选择器回来时 playbackLifecycle 仍是 NORMAL，不会 pop「复位/跟随」，
        // WS 房间连接与 LiveKit 语音也从未断开。
        if (isPlayerVisible && playbackLifecycle == PlaybackLifecycle.BACKGROUND_LOCAL_PAUSE) {
            enterForegroundAlign()
        }
    }

    override fun onPause() {
        super.onPause()
        diagnostics.event("lifecycle", "onPause; multiWindow=$isInMultiWindowMode")
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.Q && isPlayerVisible && isInMultiWindowMode) {
            disableMicOnFocusLoss()
        }
    }

    override fun onTopResumedActivityChanged(isTopResumed: Boolean) {
        super.onTopResumedActivityChanged(isTopResumed)
        diagnostics.event("lifecycle", "onTopResumedActivityChanged=$isTopResumed")
        if (!isTopResumed) disableMicOnFocusLoss()
    }

    override fun onStop() {
        super.onStop()
        diagnostics.event(
            "lifecycle",
            "onStop; multiWindow=$isInMultiWindowMode voice=$voiceEnabled " +
                "lifecycle=$playbackLifecycle picking=$pickingVideoInRoom"
        )
        if (!isPlayerVisible) return
        // ★ Issue #16：正在用系统文件选择器做房内换片（Android SAF 会让 Activity 走 onStop/onStart）。
        // 这时不做"切后台本机暂停"：不断开 LiveKit 语音、不挂起房间同步、不写切出位置、不暂停播放器，
        // 选择器打开期间房间连接与语音全程保持不断；选完后继续换片。
        if (pickingVideoInRoom) {
            diagnostics.event("lifecycle", "onStop skipped background pause: in-room video picker open")
            return
        }
        enterBackgroundLocalPause()
    }

    override fun onDestroy() {
        diagnostics.event("app", "destroy")
        mainHandler.removeCallbacksAndMessages(null)
        audioManager.unregisterAudioDeviceCallback(audioDeviceCallback)
        resetVoiceState()
        engine?.close()
        engine = null
        releasePlayer()
        super.onDestroy()
    }

    private fun dp(value: Int): Int = (value * resources.displayMetrics.density).roundToInt()

    private fun formatFileSize(bytes: Long): String = when {
        bytes >= 1024L * 1024L * 1024L ->
            String.format(Locale.CHINA, "%.1f GB", bytes / 1024.0 / 1024.0 / 1024.0)
        bytes >= 1024L * 1024L ->
            String.format(Locale.CHINA, "%.1f MB", bytes / 1024.0 / 1024.0)
        bytes >= 1024L -> String.format(Locale.CHINA, "%.0f KB", bytes / 1024.0)
        else -> "$bytes B"
    }
}
