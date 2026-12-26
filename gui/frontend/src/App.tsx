import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type { ReactNode } from 'react'
import './App.css'
import {
  ChooseVideo,
  ClearLogs,
  CopyText,
  CreateRoom,
  GetConfig,
  GetLogs,
  DebugIntent,
  GetState,
  JoinRoom,
  LeaveRoom,
  LogMsg,
  LoadVideo,
  PingServer,
  SaveConfig,
  Seek,
  SetAlwaysOnTop,
  SetRate,
  SetVerifyMode,
  SetVideoRect,
  SetVolume,
  ShowVideoHost,
  SwitchVideo,
  ToggleFullscreen,
  TogglePlay,
} from '../wailsjs/go/main/App'
import { EventsOn } from '../wailsjs/runtime/runtime'
import {
  IconAlert, IconArrowRight, IconBack, IconCheck, IconClose, IconCopy,
  IconExitFullscreen, IconFilm, IconForward10, IconFullscreen, IconLink, IconLog,
  IconMic, IconMicOff, IconMute, IconPause, IconPin, IconPlay, IconPlus, IconRewind10,
  IconSettings, IconSpeakerSlash, IconUsers, IconVolume,
} from './Icons'
import { useVoice } from './useVoice'
import { useDucking } from './useDucking'
import { listDevices, onDeviceChange, planFallback, DEFAULT_DEVICE_ID, needsDevicePermission } from './voice-devices'
import type { VoiceDeviceLists } from './voice-devices'
import { requestMicPermission } from './voice'
import { VoiceCallControl } from './VoiceCallControl'
import { IDLE_HIDE_MS, canAutoHide, shouldHideControls, shouldHideCursor } from './idle-ui'
import type { IdleContext } from './idle-ui'
import {
  MAX_ROOM_CODE_LEN, filterRoomCodeChars, normalizeRoomCode, roomCodeLength, validateRoomCode,
} from './room-code'
// Issue #18：片源一致性纯逻辑（与 server/main.go、gui/app.go 同口径；node --test 可直接覆盖）
import {
  badMembers as verifyBadMembers, isHost as verifyIsHost, isHostMember, isSwitchWaiting, memberMatch,
  playBlockReason as verifyPlayBlockReason, selfMismatched as verifySelfMismatched, switchActionLabel, verifyModeLabel,
} from './verify'
import type { VerifyMode } from './verify'

type Page = 'home' | 'create' | 'join' | 'player'
type Panel = null | 'members' | 'settings' | 'logs'

// Issue #18：成员带片源一致性字段（fileMatch: ok / mismatch / pending、isHost、fileHash、size）。
type Member = {
  name: string; state: string; file?: string; duration?: number; online: boolean
  size?: number; fileHash?: string; fileMatch?: string; isHost?: boolean
  /** Issue #16：成员最近一次对齐的房间片源世代 */
  videoEpoch?: number
}
type Video = { path: string; name: string; size: number }
type Notice = { id: number; text: string; kind: 'info' | 'warn' | 'error' }

// 设备列表的初始值：只有「系统默认」一项，enumerateDevices 回来后再填
const EMPTY_DEVICE_LISTS: VoiceDeviceLists = {
  mics: [{ deviceId: DEFAULT_DEVICE_ID, label: '系统默认' }],
  speakers: [{ deviceId: DEFAULT_DEVICE_ID, label: '系统默认' }],
}

const fmtTime = (s: number) => {
  if (!isFinite(s) || s < 0) s = 0
  const h = Math.floor(s / 3600)
  const m = Math.floor((s % 3600) / 60)
  const sec = Math.floor(s % 60)
  const mm = String(m).padStart(2, '0')
  const ss = String(sec).padStart(2, '0')
  return h > 0 ? `${h}:${mm}:${ss}` : `${mm}:${ss}`
}

const fmtSize = (n: number) => {
  if (!n) return ''
  if (n > 1024 ** 3) return (n / 1024 ** 3).toFixed(1) + ' GB'
  if (n > 1024 ** 2) return (n / 1024 ** 2).toFixed(0) + ' MB'
  return (n / 1024).toFixed(0) + ' KB'
}

const stateCn = (s: string) => {
  switch (s) {
    case 'playing': return '正在播放'
    case 'paused': return '已暂停'
    case 'buffering': return '正在缓冲'
    default: return '在线'
  }
}

const stateDot = (s: string) => {
  switch (s) {
    case 'playing': return 'dot-play'
    case 'paused': return 'dot-pause'
    case 'buffering': return 'dot-buffer'
    default: return 'dot-idle'
  }
}

// 回环地址只有本机能连——朋友永远接不上。
// 两个人各自连着自己的服务器时，界面都显示"已连接"，但互相看不到对方，
// 这正是 v0.5 之后最容易被误判成"同步坏了"的情况。
const isLoopback = (s?: string) => {
  const h = (s || '').trim().toLowerCase()
  return h.startsWith('127.') || h.startsWith('localhost') || h.startsWith('0.0.0.0') || h.startsWith('[::1]') || h.startsWith('::1')
}

export default function App() {
  const [page, setPage] = useState<Page>('home')
  const [panel, setPanel] = useState<Panel>(null)

  const [server, setServer] = useState('')
  const [name, setName] = useState('')
  const [video, setVideo] = useState<Video | null>(null)
  const [roomInput, setRoomInput] = useState('')
  // issue #17：创建页的可选「自定义房间名」（留空 = 服务器随机生成 6 位码）
  const [customRoom, setCustomRoom] = useState('')
  const [password, setPassword] = useState('')

  const [room, setRoom] = useState('')
  const [conn, setConn] = useState('idle')
  const [members, setMembers] = useState<Member[]>([])
  // Issue #18：房间级校验信息（房主 / 校验模式 / 参考片源）与"我"的昵称。
  // 一旦房间有参考片源（refHash 或 refDuration > 0）且任一在线成员 fileMatch != ok，
  // 播放被拦截（与服务端/Go 侧双拦截口径一致）。
  const [host, setHost] = useState('')
  const [verifyMode, setVerifyModeState] = useState('strict')
  const [refFile, setRefFile] = useState('')
  const [refDuration, setRefDuration] = useState(0)
  const [refHash, setRefHash] = useState('')
  // Issue #16：房间片源世代 / 最近一次切换参考片源的人（hello / members 下发）
  const [videoEpoch, setVideoEpoch] = useState(0)
  const [refSwitcher, setRefSwitcher] = useState('')
  const [myName, setMyName] = useState('')
  const [mismatchNotice, setMismatchNotice] = useState('')
  // Issue #16：收到别人 switchVideo 通知后的醒目横幅（由 room:videoSwitched 写入，选片成功后清掉）
  const [switchNotice, setSwitchNotice] = useState<{ operator: string; file: string; videoEpoch: number } | null>(null)
  const switchNoticeTimer = useRef<number>(0)
  const [pos, setPos] = useState(0)
  const [dur, setDur] = useState(0)
  const [paused, setPaused] = useState(true)
  const [rate, setRate] = useState(1)
  const [volume, setVolume] = useState(100)
  const [full, setFull] = useState(false)
  const [scrubbing, setScrubbing] = useState(false)
  const [ctrlVisible, setCtrlVisible] = useState(true)
  // issue #4：播放期间鼠标静止后连指针一起隐藏（原来只有全屏才隐藏控制条）
  const [cursorHidden, setCursorHidden] = useState(false)
  // 鼠标停在控制条/顶栏上时不自动隐藏——否则想点按钮还得先晃一下鼠标
  const [hoverUi, setHoverUi] = useState(false)
  // issue #9 / #10：窗口置顶、关窗最小化到托盘（都在 Go 侧持久化）
  const [alwaysOnTop, setAlwaysOnTopState] = useState(false)
  const [closeToTray, setCloseToTrayState] = useState(true)
  const [osd, setOsd] = useState('')
  // 加入房间时如果服务器告诉我们"这房间本来不存在"，说明进错了地方，
  // 必须阻断式提示，不能只用 Toast（设计稿 4.3）。
  const [joinWarn, setJoinWarn] = useState<{ room: string; server: string } | null>(null)

  const [notices, setNotices] = useState<Notice[]>([])
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const [logs, setLogs] = useState('')
  const [serverCheck, setServerCheck] = useState('')
  const [confirmLeave, setConfirmLeave] = useState(false)
  const [version, setVersion] = useState('')

  const videoRef = useRef<HTMLDivElement>(null)
  const hideTimer = useRef<number>(0)
  const noticeId = useRef(0)
  const osdTimer = useRef<number>(0)
  const clickTimer = useRef<number>(0)
  // 方向键连按时，用它累积目标进度：mpv 跳转有延迟，
  // 不能每次都拿"当前播放位置"当基准，否则按住右键会原地打转。
  const seekPending = useRef<number | null>(null)
  const seekTimer = useRef<number>(0)
  // 本次点的是"加入"还是"创建"，用来判断 hello.created 是否意味着进错房间
  const joinAttempt = useRef('')
  // issue #17：IME 合成状态（composing=正在拼音；justEnded=合成刚结束、等吞掉紧随的 input）
  const roomIme = useRef({ composing: false, justEnded: false })
  const customRoomIme = useRef({ composing: false, justEnded: false })

  const toast = useCallback((text: string, kind: Notice['kind'] = 'info') => {
    const id = ++noticeId.current
    setNotices((prev) => [...prev.slice(-3), { id, text, kind }])
    window.setTimeout(() => setNotices((prev) => prev.filter((n) => n.id !== id)), 4000)
  }, [])

  // 语音子系统的唯一入口（T03）。所有 UI 分支只读 voice.voiceUiVisible()，
  // 本文件不再出现 "if (voiceCfg)" 这类散落判断（§7.5）。
  // 当前昵称的 ref：事件回调里不用依赖 name 的重订阅，也能拿到「我是谁」
  const myNameRef = useRef('')
  const nameRef = useRef('')
  useEffect(() => { myNameRef.current = (myName || name).trim(); nameRef.current = name }, [myName, name])

  const voice = useVoice({ active: page === 'player', toast })
  const vis = voice.voiceUiVisible()
  // 会话读写口（设备切换用）。它是稳定引用，放进 effect 依赖里不会让设备列表反复重列。
  const voiceSession = voice.session

  // 说话时压低影片音量（T06）：ducking 开关持久化在 config.ducking（缺省开）
  const [duckEnabled, setDuckEnabled] = useState(true)
  useEffect(() => {
    GetConfig().then((c: any) => {
      if (typeof c?.ducking === 'boolean') setDuckEnabled(c.ducking)
    }).catch(() => undefined)
  }, [])

  // 稳定引用：避免每次 App 重渲染都让 useDucking 重新订阅电平回调
  const applyVideoVolume = useCallback((v: number) => {
    SetVolume(v).catch(() => undefined)
  }, [])

  const duck = useDucking({
    enabled: duckEnabled,
    active: page === 'player',
    micOn: voice.micOn,
    paused,
    initialBase: volume,
    subscribeLevel: voice.subscribeLevel,
    // 唯一的下发出口：ducking 决定发 base 还是压低值
    apply: applyVideoVolume,
  })

  /* ---------- T07：语音设备（枚举 / 热插拔回退 / 重试麦克风） ---------- */

  const [micDeviceId, setMicDeviceId] = useState('')
  const [speakerDeviceId, setSpeakerDeviceId] = useState('')
  const [deviceLists, setDeviceLists] = useState<VoiceDeviceLists>(EMPTY_DEVICE_LISTS)
  const micDeviceRef = useRef('')
  const speakerDeviceRef = useRef('')
  // issue #5：只做一次"要权限再列设备"，避免每次渲染/切页都弹麦克风授权
  const devicesPrimed = useRef(false)
  // issue #6：语音通话关掉再打开时恢复到这个音量（0 的话回默认 100%）
  const lastVoiceGain = useRef(100)
  useEffect(() => {
    if (voice.gainPct > 0) lastVoiceGain.current = voice.gainPct
  }, [voice.gainPct])

  /** 语音相关字段的持久化：一律 GetConfig() 合并后 SaveConfig，绝不用局部对象覆盖 server/name/lastVideo */
  const saveVoiceConfig = useCallback(async (patch: Record<string, unknown>) => {
    try {
      const c: any = await GetConfig()
      await SaveConfig({
        server: c?.server ?? '',
        name: c?.name ?? '',
        lastVideo: c?.lastVideo ?? '',
        ...patch,
      } as any)
    } catch (e: any) {
      LogMsg('[voice] 保存语音配置失败: ' + String(e))
    }
  }, [])

  // 启动：读已保存的设备选择 + 列一次设备
  /**
   * 列设备（issue #5）。
   * askPermission=true 时：如果列表里一个真实设备都没有，先用 getUserMedia（音频）把权限拿到手
   * 再列一次 —— WebView2（Chromium）未授权前 enumerateDevices 的 deviceId/label 全是空串，
   * 过滤后只剩「系统默认」，这正是"只显示默认设备"的根因。
   */
  const refreshDevices = useCallback(async (askPermission: boolean, notify: boolean) => {
    let lists = await listDevices()
    if (askPermission && needsDevicePermission(lists)) {
      const ok = await requestMicPermission()
      LogMsg(`[voice] 设备列表为空，先要权限 permission=${ok}`)
      if (ok) lists = await listDevices()
    }
    LogMsg(`[voice] devices mic=${lists.mics.length - 1} speaker=${lists.speakers.length - 1}`)
    setDeviceLists(lists)

    // QA P2-1：列表里一个真实设备都没有（= 还没授权，见 planFallback 注释）时，
    // 只更新展示，绝不能拿"只有系统默认"去判定"用户上次选的设备不在了"——
    // 那会把已保存的 deviceId 清成 '' 并落盘，等授权后就没有"上次选择"可沿用。
    const micPlan = planFallback(micDeviceRef.current, lists.mics, lists)
    if (micPlan.apply && micPlan.next !== micDeviceRef.current) {
      LogMsg(`[voice] device fallback mic ${micDeviceRef.current || 'default'}→default`)
      micDeviceRef.current = micPlan.next
      setMicDeviceId(micPlan.next)
      void saveVoiceConfig({ micDeviceId: micPlan.next })
      void voiceSession()?.setMicDevice(micPlan.next)
      if (notify) toast('麦克风已断开，已切回系统默认', 'warn')
    }

    const speakerPlan = planFallback(speakerDeviceRef.current, lists.speakers, lists)
    if (speakerPlan.apply && speakerPlan.next !== speakerDeviceRef.current) {
      LogMsg(`[voice] device fallback speaker ${speakerDeviceRef.current || 'default'}→default`)
      speakerDeviceRef.current = speakerPlan.next
      setSpeakerDeviceId(speakerPlan.next)
      void saveVoiceConfig({ speakerDeviceId: speakerPlan.next })
      void voiceSession()?.setSpeakerDevice(speakerPlan.next)
      if (notify) toast('扬声器已断开，已切回系统默认', 'warn')
    }
  }, [saveVoiceConfig, toast, voiceSession])

  useEffect(() => {
    GetConfig().then((c: any) => {
      if (typeof c?.micDeviceId === 'string') {
        micDeviceRef.current = c.micDeviceId
        setMicDeviceId(c.micDeviceId)
      }
      if (typeof c?.speakerDeviceId === 'string') {
        speakerDeviceRef.current = c.speakerDeviceId
        setSpeakerDeviceId(c.speakerDeviceId)
      }
    }).catch(() => undefined)

    let alive = true
    void (async () => {
      if (!alive) return
      await refreshDevices(false, false) // 启动时只回退不提示（避免开机弹提示，§3.6）
    })()
    const off = onDeviceChange(() => { void refreshDevices(true, true) })
    return () => {
      alive = false
      off()
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [refreshDevices])

  // issue #5：真正有语音能力（进到带语音的房间）后，补一次"要权限再列设备"。
  // 只在语音可用时做：没有语音的房间不该弹麦克风授权。
  useEffect(() => {
    if (!vis.devices || devicesPrimed.current) return
    devicesPrimed.current = true
    void refreshDevices(true, false)
  }, [vis.devices, refreshDevices])

  const chooseMic = async (deviceId: string) => {
    micDeviceRef.current = deviceId
    setMicDeviceId(deviceId)
    await saveVoiceConfig({ micDeviceId: deviceId })
    await voice.session()?.setMicDevice(deviceId)
  }

  const chooseSpeaker = async (deviceId: string) => {
    speakerDeviceRef.current = deviceId
    setSpeakerDeviceId(deviceId)
    await saveVoiceConfig({ speakerDeviceId: deviceId })
    await voice.session()?.setSpeakerDevice(deviceId)
  }

  /** Q5：重试麦克风 —— 成功后按钮消失、控制条麦克风恢复可点、清掉"仅可听" */
  const retryMic = async () => {
    const ok = await voice.retryMic()
    LogMsg(`[voice] retry mic ok=${ok}`)
    if (ok) {
      // 设备列表也会随授权变化（issue #5：授权前 deviceId/label 都是空串），重列一次
      await refreshDevices(false, false)
    }
  }

  /**
   * 设置面板「语音」分区内容（T06 ducking + T07 设备）。
   * ★ 门控：房间没有语音能力（服务端没配 LiveKit / 未进房）时**整段为 null**，
   * 分区外壳与 ducking 开关一起消失 —— PRD US-10 AC1 要求「全部不出现，不是置灰」。
   * 设备下拉本身仍按环境能力判断（分区在播放中可达，见 §5.5 的 T07 裁决）。
   */
  const voiceSettingsBody = vis.devices ? (
    <>
      <div className="settings-row">
        <div className="settings-row-main">
          <span className="settings-row-title">说话时压低影片音量</span>
          <span className="dim small">检测到说话音量明显高于环境噪声时才把影片降到约 30%（最低保留 8%），安静约 1 秒恢复；单纯开麦不会压低</span>
        </div>
        <label className="switch" data-voice="ducking" title="说话时压低影片音量">
          <input
            type="checkbox"
            checked={duckEnabled}
            onChange={(e) => { void toggleDucking(e.currentTarget.checked) }}
          />
          <span className="switch-track" />
        </label>
      </div>

      {/* P2-1：麦克风下拉按**运行时能不能真采集**判断（voiceUiVisible().micDevice = 有语音 && micAvailable），
          不是环境有没有 getUserMedia —— 只听不说时按 PRD §5.5“仅保留扬声器”。 */}
      {vis.micDevice && (
        <label className="settings-row">
          <span className="settings-row-main">
            <span className="settings-row-title">麦克风</span>
            <span className="dim small">切换后立即重采，无需离房</span>
          </span>
          <select
            className="input select"
            data-voice="mic-device"
            value={micDeviceId}
            onChange={(e) => { void chooseMic(e.currentTarget.value) }}>
            {deviceLists.mics.map((d) => (
              <option key={d.deviceId || 'default-mic'} value={d.deviceId}>{d.label}</option>
            ))}
          </select>
        </label>
      )}

      {/* Q2：setSinkId 不存在时**整行不渲染**（隐藏而非置灰） */}
      {vis.speakerDevice && (
        <label className="settings-row">
          <span className="settings-row-main">
            <span className="settings-row-title">扬声器</span>
            <span className="dim small">对方语音从这里放</span>
          </span>
          <select
            className="input select"
            data-voice="speaker-device"
            value={speakerDeviceId}
            onChange={(e) => { void chooseSpeaker(e.currentTarget.value) }}>
            {deviceLists.speakers.map((d) => (
              <option key={d.deviceId || 'default-speaker'} value={d.deviceId}>{d.label}</option>
            ))}
          </select>
        </label>
      )}

      {/* 降级说明 + Q5 重试麦克风：只在语音可用（有房间）且麦克风不可用时出现 */}
      {voice.caps.mic && !voice.micAvailable && (
        <div className="settings-row">
          <div className="settings-row-main">
            <span className="settings-row-title">当前环境无法使用麦克风，仅可听</span>
            <span className="dim small">对方语音照常播放；插上麦克风后点右侧重试</span>
          </div>
          <button className="btn sm" data-voice="retry-mic" onClick={() => { void retryMic() }}>
            重试麦克风
          </button>
        </div>
      )}
    </>
  ) : null

  // 轻量 OSD：调音量 / 快进快退时在画面下方闪一下，不堆通知
  const showOsd = useCallback((text: string) => {
    setOsd(text)
    window.clearTimeout(osdTimer.current)
    osdTimer.current = window.setTimeout(() => setOsd(''), 1200)
  }, [])

  // 把视频区矩形同步给 Go，Go 据此摆放 mpv 宿主子窗口
  const syncRect = useCallback(() => {
    const el = videoRef.current
    if (!el || page !== 'player') return
    const r = el.getBoundingClientRect()
    SetVideoRect(r.left, r.top, r.width, r.height, window.innerWidth, window.innerHeight)
  }, [page])

  // 进入播放页才让 mpv 画面出现，回到首页则隐藏
  useEffect(() => {
    if (page === 'player') ShowVideoHost(true)
    else ShowVideoHost(false)
  }, [page])

  useEffect(() => {
    syncRect()
    const el = videoRef.current
    const ro = new ResizeObserver(() => syncRect())
    if (el) ro.observe(el)
    window.addEventListener('resize', syncRect)
    const t = window.setInterval(syncRect, 700)
    return () => {
      ro.disconnect()
      window.removeEventListener('resize', syncRect)
      window.clearInterval(t)
    }
  }, [syncRect])

  // 自动化联调入口：带环境变量启动时自动载片并进房，正常使用不会走到
  useEffect(() => {
    LogMsg('界面已挂载')
    DebugIntent().then(async (d: any) => {
      LogMsg('调试意图: ' + JSON.stringify(d))
      if (!d?.video) return
      const nm = d.name || '测试端'
      const srv = d.server || '127.0.0.1:18998'
      setName(nm)
      setServer(srv)
      try {
        const v: any = await LoadVideo(d.video)
        if (v) setVideo({ path: v.path, name: v.name, size: v.size })
        // 调试入口只在内存里改服务器地址，绝不写 config.json：
        // 以前这里会 SaveConfig，把 127.0.0.1 永久写进用户配置，
        // 于是分发包自带的公网地址被顶掉，两个人各自连到不同服务器。
        await SaveConfig({ name: nm, lastVideo: d.video } as any)
        if (d.room === 'new') {
          joinAttempt.current = ''
          await CreateRoom('', nm, '')
        } else if (d.room) {
          joinAttempt.current = normalizeRoomCode(d.room)
          setRoomInput(d.room)
          await JoinRoom(d.room, nm, '')
        }
        // 联调用的额外动作：seek=秒数，toggle=1 表示播放/暂停一次
        if (d.seek) {
          window.setTimeout(() => { Seek(Number(d.seek)).catch(() => { }) }, 1500)
        }
        if (d.toggle === '1') {
          window.setTimeout(() => { TogglePlay().catch(() => { }) }, 1800)
        }
      } catch (e: any) {
        setError(String(e))
      }
    }).catch((e: any) => LogMsg('调试入口失败: ' + String(e)))
  }, [])

  useEffect(() => {
    GetConfig().then((c: any) => {
      if (c?.server) setServer(c.server)
      if (c?.name) setName(c.name)
      // issue #9 / #10：窗口置顶与"关窗最小化到托盘"都从配置还原
      if (typeof c?.alwaysOnTop === 'boolean') setAlwaysOnTopState(c.alwaysOnTop)
      if (typeof c?.closeToTray === 'boolean') setCloseToTrayState(c.closeToTray)
    }).catch(() => { })
    GetState().then((s: any) => { if (s?.version) setVersion(String(s.version)) }).catch(() => { })
    EventsOn('host:error', (m: string) => setError(String(m)))
  }, [])

  // Issue #18：把 hello / members 的房间级校验信息写进状态（稳定引用，可放进 effect 依赖）。
  const applyRoomMeta = useCallback((d: any) => {
    if (!d) return
    if (typeof d.host === 'string') setHost(d.host)
    if (typeof d.verifyMode === 'string' && d.verifyMode) {
      setVerifyModeState(d.verifyMode === 'lenient' ? 'lenient' : 'strict')
    }
    if (typeof d.refFile === 'string') setRefFile(d.refFile)
    if (typeof d.refDuration === 'number') setRefDuration(d.refDuration)
    if (typeof d.refHash === 'string') setRefHash(d.refHash)
    // Issue #16：片源世代 / 最近切换者（hello / members / GetState 都带）
    if (typeof d.videoEpoch === 'number') setVideoEpoch(d.videoEpoch)
    if (typeof d.refSwitcher === 'string') setRefSwitcher(d.refSwitcher)
  }, [])

  /** Issue #16：收到远端 switchVideo 通知后展示醒目横幅（语音/连接不断开） */
  const showSwitchNotice = useCallback((d: any) => {
    const operator = String(d?.operator || '有成员')
    const file = String(d?.file || '')
    const epoch = typeof d?.videoEpoch === 'number' ? d.videoEpoch : 0
    setSwitchNotice({ operator, file, videoEpoch: epoch })
    toast(`${operator} 切换了新视频${file ? `「${file}」` : ''}，请选择对应本地视频（语音保持不断开）`, 'warn')
    window.clearTimeout(switchNoticeTimer.current)
    // 横幅保留较久：等用户真正选完片（fileMatch 变 ok）或超时才消失，避免一闪而过
    switchNoticeTimer.current = window.setTimeout(() => setSwitchNotice(null), 45000)
  }, [toast])

  // 房间与播放器事件
  useEffect(() => {
    const offs = [
      EventsOn('room:joined', (d: any) => {
        const code = d?.room || ''
        setRoom(code)
        setConn('connected')
        setPage('player')
        setBusy(false)
        if (Array.isArray(d?.members)) setMembers(d.members)
        // Issue #18：hello 携带房主 / 校验模式 / 参考片源
        applyRoomMeta(d)
        // 记住「我是谁」：hello 回来时昵称输入框 / 调试入口可能还没回填，用 nameRef 兜底
        const me = (myNameRef.current || nameRef.current || '').trim()
        if (me) setMyName(me)

        if (d?.again) {
          // 断线重连回来的 hello：不要再说"已加入房间"
          toast(`已重新连上房间 ${code}`)
          joinAttempt.current = ''
          return
        }
        const asked = joinAttempt.current
        joinAttempt.current = ''
        // issue #17：服务端现在对 join 不存在的房间会直接回 joinError（不会静默新建），
        // 所以 d.created 只可能是「按你的要求新建的」。这里保留 joinAttempt 的兜底：
        // 万一对面的服务器是旧版依然自动新建，界面仍要挡住用户，别让他以为进对了房间。
        if (asked && (d?.created || normalizeRoomCode(asked) !== normalizeRoomCode(code))) {
          setJoinWarn({ room: code, server })
        } else if (d?.hint) {
          // Go 侧提示（例如旧版服务器下「创建」撞到同名房间被静默加入）
          toast(String(d.hint), 'warn')
        } else if (d?.created) {
          toast(`已创建房间 ${code}，把房间码发给朋友`)
        } else {
          toast(`已加入房间 ${code}`)
        }
      }),
      EventsOn('room:state', (d: any) => {
        if (d?.reason === 'fileMismatch') {
          // Issue #18：服务端因片源不一致自动暂停/回弹，给出明确提示（不走普通"X 暂停了"）
          toast('片源不一致，服务器已自动暂停播放', 'warn')
          return
        }
        if (d?.operator) {
          if (d.reason === 'forceSeek') {
            toast(`服务器已纠正你的播放进度到 ${fmtTime(d.position)}`, 'warn')
          } else {
            const verb = d.state === 'playing' ? '继续播放' : '暂停了'
            toast(`${d.operator} ${verb} · ${fmtTime(d.position)}`)
          }
        }
      }),
      EventsOn('room:members', (m: any) => {
        // Issue #18：members 事件现在是 {members, host, verifyMode, refFile, refSize, refDuration, refHash}
        // Issue #16：还带 videoEpoch / refSwitcher
        if (Array.isArray(m)) {
          setMembers(m) // 兼容旧载荷
        } else if (m && Array.isArray(m.members)) {
          setMembers(m.members)
          applyRoomMeta(m)
        }
      }),
      EventsOn('room:videoSwitched', (d: any) => {
        // Issue #16：别的成员发起了 switchVideo（房间已重置 paused@0，自己变 pending）
        // 只提示 + 引导选片；不断开语音/连接
        showSwitchNotice(d)
      }),
      EventsOn('room:mismatch', (d: any) => {
        // Issue #18：Go 侧双拦截 / 服务端自动暂停的统一提示
        const reason = String(d?.reason || '片源校验未通过，无法播放')
        setMismatchNotice(reason)
        toast(reason, 'error')
      }),
      EventsOn('room:notice', (t: string) => toast(String(t))),
      EventsOn('room:error', (e: any) => {
        // 表单页尚未切到播放页：错误要显示在表单的错误框里（joinError 也走这里）。
        joinAttempt.current = ''
        setBusy(false)
        const msg = String(typeof e === 'string' ? e : (e?.message ?? e ?? ''))
        // Issue #18：片源校验类错误（FILE_MISMATCH / HOST_ONLY）在播放页只做醒目提示，
        // 不能把连接状态打成"已断开"（连接其实还在，只是被拦住了）。
        const code = typeof e === 'object' && e ? String((e as any).code || '') : ''
        const isVerifyErr = code === 'FILE_MISMATCH' || code === 'HOST_ONLY' || code === 'INVALID_VERIFY_MODE' ||
          msg.includes('片源校验未通过') || msg.includes('只有房主')
        if (isVerifyErr) {
          setMismatchNotice(msg || '片源校验未通过，无法播放')
          toast(msg || '片源校验未通过，无法播放', 'error')
          return
        }
        setError(msg || '加入房间失败，请稍后重试')
        setConn('disconnected')
      }),
      EventsOn('room:reconnecting', () => setConn('reconnecting')),
      EventsOn('room:closed', () => {
        setConn('reconnecting')
        toast('与服务器的连接断开，正在重连…', 'warn')
      }),
      EventsOn('player:loaded', (v: any) => {
        if (v?.path) setVideo({ path: v.path, name: v.name, size: v.size })
        // Issue #16：换片后本地时长/位置归零，等新片的时间事件再刷新（避免显示上一部片的旧进度）
        setDur(0)
        setPos(0)
      }),
      EventsOn('player:paused', (p: boolean) => setPaused(Boolean(p))),
      EventsOn('player:exited', () => toast('播放器已退出', 'warn')),
    ]
    return () => offs.forEach((off) => off())
  }, [roomInput, server, toast, applyRoomMeta, showSwitchNotice])

  // 轮询状态：进度显示不依赖事件推送，避免漏事件导致时间不动
  useEffect(() => {
    if (page !== 'player') return
    const t = window.setInterval(async () => {
      try {
        const s: any = await GetState()
        if (!s) return
        if (!scrubbing && seekPending.current === null) setPos(Number(s.position) || 0)
        if (Number(s.duration) > 0) setDur(Number(s.duration))
        setPaused(Boolean(s.paused))
        if (s.conn) setConn(s.conn)
        if (s.room) setRoom(s.room)
        if (Array.isArray(s.members)) setMembers(s.members)
        // Issue #18：房间级校验信息兜底同步（统一交给 applyRoomMeta，避免两处口径漂移）
        applyRoomMeta(s)
        if (typeof s.myName === 'string' && s.myName) setMyName(s.myName)
      } catch { /* 播放器尚未就绪 */ }
    }, 1000)
    return () => window.clearInterval(t)
  }, [page, scrubbing, applyRoomMeta])

  // 进播放页时从 mpv 读一次真实音量，之后以本地状态为准
  useEffect(() => {
    if (page !== 'player') return
    GetState().then((s: any) => {
      if (typeof s?.volume === 'number') {
        const v = Math.round(s.volume)
        setVolume(v)
        // ducking 的 base 是"用户意图值"的唯一真源，进房初始化也要喂给它
        duck.setBase(v)
      }
    }).catch(() => { })
    // duck.setBase 是稳定引用；只在换页时同步一次
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [page])

  // 播放期鼠标与控制条自动隐藏（issue #4）。
  // 以前只有全屏才隐藏控制条，窗口态播放时鼠标一直赖在画面上；
  // 现在两种状态共用一套判定（见 idle-ui.ts）：暂停 / 开抽屉 / 拖进度条 / 弹窗 /
  // 鼠标停在控制条上，都能让隐藏"让路"，一动鼠标立刻恢复。
  useEffect(() => {
    const ctx: IdleContext = {
      page,
      full,
      paused,
      panelOpen: panel !== null,
      scrubbing,
      modalOpen: confirmLeave || joinWarn !== null,
      hoveringUi: hoverUi,
    }
    window.clearTimeout(hideTimer.current)
    setCursorHidden(false)
    if (!canAutoHide(ctx)) {
      setCtrlVisible(true)
      return
    }
    const arm = () => {
      window.clearTimeout(hideTimer.current)
      hideTimer.current = window.setTimeout(() => {
        if (shouldHideCursor(ctx)) setCursorHidden(true)
        if (shouldHideControls(ctx)) setCtrlVisible(false)
      }, IDLE_HIDE_MS)
    }
    const wake = () => {
      setCursorHidden(false)
      setCtrlVisible(true)
      arm()
    }
    arm()
    window.addEventListener('mousemove', wake)
    window.addEventListener('mousedown', wake)
    window.addEventListener('keydown', wake)
    window.addEventListener('wheel', wake)
    return () => {
      window.removeEventListener('mousemove', wake)
      window.removeEventListener('mousedown', wake)
      window.removeEventListener('keydown', wake)
      window.removeEventListener('wheel', wake)
      window.clearTimeout(hideTimer.current)
    }
  }, [page, full, paused, panel, scrubbing, confirmLeave, joinWarn, hoverUi])

  const pickVideo = async () => {
    setError('')
    try {
      const r: any = await ChooseVideo()
      if (!r) return
      setVideo({ path: r.path, name: r.name, size: r.size })
    } catch (e: any) {
      setError(String(e))
    }
  }

  const doCreate = async () => {
    setError('')
    if (!video) { setError('请先选择一部本地视频'); return }
    if (!name.trim()) { setError('请填写昵称'); return }
    // issue #17：自定义房间名选填；填了就必须合法（与服务端同一套规则，本地先拦一道）
    const custom = normalizeRoomCode(customRoom)
    if (custom) {
      const msg = validateRoomCode(custom)
      if (msg) { setError(msg); return }
    }
    if (isLoopback(server)) {
      // 不阻断，但要让人知道：朋友连不上这台机器
      toast('服务器填的是本机回环地址，只有这台电脑能连', 'warn')
    }
    setBusy(true)
    joinAttempt.current = ''
    try {
      await SaveConfig({ server, name, lastVideo: video.path } as any)
      await CreateRoom(custom, name.trim(), password)
    } catch (e: any) {
      setBusy(false)
      setError(String(e))
    }
  }

  const doJoin = async () => {
    setError('')
    const code = normalizeRoomCode(roomInput)
    if (!code) { setError('请填写房间名'); return }
    const msg = validateRoomCode(code)
    if (msg) { setError(msg); return }
    if (!video) { setError('请先选择一部本地视频'); return }
    if (!name.trim()) { setError('请填写昵称'); return }
    if (isLoopback(server)) {
      toast('服务器填的是本机回环地址，朋友连不上这台电脑', 'warn')
    }
    setBusy(true)
    joinAttempt.current = code
    try {
      await SaveConfig({ server, name, lastVideo: video.path } as any)
      await JoinRoom(code, name.trim(), password)
    } catch (e: any) {
      setBusy(false)
      setError(String(e))
    }
  }

  // issue #17：房间名输入框的通用处理 ——
  // IME 合成期间（中文拼音还没上屏）原样保存原始文本并只做长度截断，绝不改写大小写/去字符，
  // 否则合成会被打断、永远打不出汉字；合成结束后再过滤非法字符。
  // 注意：React 的 onCompositionEnd 在末尾的 input 事件之前触发，用 justEnded 标记
  // 吞掉紧随其后的那一次 input，避免对已合成的值重复过滤（那一下同样可能打断输入法）。
  const onRoomCodeChange = (
    raw: string,
    st: { composing: boolean; justEnded: boolean },
    set: (v: string) => void,
  ) => {
    if (st.composing) {
      set(Array.from(raw).slice(0, MAX_ROOM_CODE_LEN + 2).join(''))
      return
    }
    if (st.justEnded) {
      st.justEnded = false
      return
    }
    // 纯 ASCII 路径也顺手规范成大写（汉字不受影响），输入框显示的永远是大写。
    set(filterRoomCodeChars(normalizeRoomCode(raw)))
  }
  const onRoomCodeCompositionStart = (st: { composing: boolean; justEnded: boolean }) => {
    st.composing = true
    st.justEnded = false
  }
  const onRoomCodeCompositionEnd = (
    raw: string,
    st: { composing: boolean; justEnded: boolean },
    set: (v: string) => void,
  ) => {
    st.composing = false
    st.justEnded = true
    set(filterRoomCodeChars(normalizeRoomCode(raw)))
  }

  const toggle = async () => {
    // Issue #18：被片源校验拦截时，播放按钮显示为禁用态但仍然可点——
    // 点击给出明确原因（toast），绝不向后端发 TogglePlay 起播请求。
    if (playBlocked) {
      const msg = blockReason || '片源校验未通过，无法播放'
      setMismatchNotice(msg)
      toast(msg, 'error')
      return
    }
    try {
      const p = await TogglePlay()
      setPaused(Boolean(p))
    } catch (e: any) { toast(String(e), 'error') }
  }

  // Issue #18：房主切换校验模式（strict / lenient），成功后以服务器广播的 members 为准
  const changeVerifyMode = async (mode: string) => {
    try {
      await SetVerifyMode(mode)
      LogMsg(`[verify] 请求切换校验模式 ${mode}`)
    } catch (e: any) {
      toast(String(e), 'error')
    }
  }

  /**
   * Issue #16 房内换片：不离开房间、不断开语音。
   * Go 侧负责弹文件框、IPC loadfile、按决策发 switchVideo / fileInfo、并推送 player:loaded。
   * 用户取消对话框时 Go 返回 nil，一切照旧。
   */
  const switchVideo = async () => {
    setError('')
    try {
      await SwitchVideo()
      setMismatchNotice('')
      // 选片成功后横幅交给 members 广播里的 fileMatch 状态决定（见 switchBannerVisible）
      LogMsg('[switch] 已请求房内换片（不断开语音）')
    } catch (e: any) {
      toast(String(e), 'error')
    }
  }

  const doSeek = async (v: number) => {
    setPos(v)
    try { await Seek(v) } catch (e: any) { toast(String(e), 'error') }
  }

  // 相对跳转：连按方向键时以"上一次的目标"为基准累积，
  // 否则 mpv 还没跳完就去读当前位置，按住右键会原地打转。
  // 连续按键只在停手 260ms 后发一条 seek，服务端那边还有 120ms 防抖。
  const nudgeSeek = (delta: number) => {
    const base = seekPending.current ?? pos
    const max = dur > 0 ? Math.max(0, dur - 0.3) : base + delta
    const target = Math.max(0, Math.min(max, base + delta))
    seekPending.current = target
    setScrubbing(true)
    setPos(target)
    showOsd(`${delta > 0 ? '快进' : '快退'} ${Math.abs(delta)} 秒 · ${fmtTime(target)}`)
    window.clearTimeout(seekTimer.current)
    seekTimer.current = window.setTimeout(() => {
      const v = seekPending.current ?? target
      seekPending.current = null
      setScrubbing(false)
      doSeek(v)
    }, 260)
  }

  const changeRate = async (r: number) => {
    setRate(r)
    try { await SetRate(r) } catch (e: any) { toast(String(e), 'error') }
  }

  /**
   * 所有改影片音量的入口（滑杆 / ↑↓ / M 静音 / OSD 提示）都收敛到这里（T06 §3.4）。
   * 这里只改"用户意图值"，真正下发由 useDucking 决定（下沉中发 round(base*0.3)，否则发 base）——
   * 这样"下沉期间手调音量，松口后恢复到新值"才是天然成立的（US-8 AC4）。
   */
  const changeVolume = (v: number) => {
    const next = Math.max(0, Math.min(100, Math.round(v)))
    setVolume(next)
    duck.setBase(next)
  }

  /** ducking 开关：只持久化这一个字段，合并其他字段后落盘（不覆盖 server/name/lastVideo） */
  const toggleDucking = async (on: boolean) => {
    setDuckEnabled(on)
    LogMsg(`[voice] ducking switch=${on}`)
    try {
      const c: any = await GetConfig()
      await SaveConfig({
        server: c?.server ?? '',
        name: c?.name ?? '',
        lastVideo: c?.lastVideo ?? '',
        ducking: on,
      } as any)
    } catch (e: any) {
      LogMsg('[voice] 保存 ducking 失败: ' + String(e))
    }
  }

  /** 窗口置顶开关（issue #9）：Go 侧立即生效并落盘，重启后由 domReady 还原 */
  const toggleAlwaysOnTop = async (on: boolean) => {
    try {
      const v = await SetAlwaysOnTop(on)
      setAlwaysOnTopState(Boolean(v))
      showOsd(v ? '窗口已置顶' : '已取消置顶')
      toast(v ? '窗口已置顶，始终显示在最前' : '已取消窗口置顶')
    } catch (e: any) {
      toast(String(e), 'error')
    }
  }

  /** 关窗最小化到托盘（issue #10）：关掉就恢复"点关闭直接退出程序"的老行为 */
  const toggleCloseToTray = async (on: boolean) => {
    setCloseToTrayState(on)
    try {
      const c: any = await GetConfig()
      await SaveConfig({
        server: c?.server ?? '',
        name: c?.name ?? '',
        lastVideo: c?.lastVideo ?? '',
        closeToTray: on,
      } as any)
      toast(on ? '关闭窗口后将最小化到托盘，程序仍在后台运行' : '关闭窗口将直接退出程序')
    } catch (e: any) {
      LogMsg('[window] 保存 closeToTray 失败: ' + String(e))
    }
  }

  const nudgeVolume = (delta: number) => {
    const target = Math.max(0, Math.min(100, volume + delta))
    if (target === volume) return
    changeVolume(target)
    showOsd(target === 0 ? '静音' : `音量 ${Math.round(target)}%`)
  }

  const toggleFull = async () => {
    const f = await ToggleFullscreen()
    setFull(Boolean(f))
    window.setTimeout(syncRect, 260)
  }

  // 画面单击 = 播放/暂停；双击 = 全屏。
  // 单击要等 200ms 再执行，否则双击会先触发两次暂停/播放。
  const onSurfaceClick = () => {
    window.clearTimeout(clickTimer.current)
    clickTimer.current = window.setTimeout(() => { toggle() }, 200)
  }

  const onSurfaceDoubleClick = () => {
    window.clearTimeout(clickTimer.current)
    toggleFull()
  }

  const leave = async () => {
    setConfirmLeave(false)
    await LeaveRoom().catch(() => { })
    setPage('home')
    setRoom('')
    setMembers([])
    setConn('idle')
    setPos(0)
    setDur(0)
    setPaused(true)
    setCtrlVisible(true)
    setCursorHidden(false)
    // Issue #18：房间级校验信息属于上一个房间，离房清空
    setHost('')
    setVerifyModeState('strict')
    setRefFile('')
    setRefDuration(0)
    setRefHash('')
    setMismatchNotice('')
    // Issue #16：换片相关状态属于上一个房间，离房清空
    setVideoEpoch(0)
    setRefSwitcher('')
    setSwitchNotice(null)
    window.clearTimeout(switchNoticeTimer.current)
  }

  // 播放页键盘快捷键：空格播放/暂停，左右快进快退，上下调音量，
  // F 全屏，M 静音，Esc 关成员浮层/退全屏。
  // 表单页有输入框，所以只在播放页且焦点不在输入框时接管。
  useEffect(() => {
    if (page !== 'player') return
    const onKey = (e: KeyboardEvent) => {
      const el = e.target as HTMLElement | null
      if (el && (el.tagName === 'INPUT' || el.tagName === 'TEXTAREA' || el.isContentEditable)) return
      // 抽屉打开时只允许 Esc 关抽屉，其它快捷键一律让位（避免"面板里按空格把片子播了"）
      if (panel === 'logs' || panel === 'settings') {
        if (e.key === 'Escape') {
          e.preventDefault()
          setPanel(null)
        }
        return
      }
      if (e.ctrlKey || e.altKey || e.metaKey) return

      const big = e.shiftKey ? 30 : 5
      switch (e.key) {
        case ' ':
        case 'Spacebar':
          e.preventDefault()
          toggle()
          break
        case 'ArrowLeft':
          e.preventDefault()
          nudgeSeek(-big)
          break
        case 'ArrowRight':
          e.preventDefault()
          nudgeSeek(big)
          break
        case 'ArrowUp':
          e.preventDefault()
          nudgeVolume(5)
          break
        case 'ArrowDown':
          e.preventDefault()
          nudgeVolume(-5)
          break
        case 'f':
        case 'F':
          e.preventDefault()
          toggleFull()
          break
        case 'm':
        case 'M':
          e.preventDefault()
          changeVolume(volume > 0 ? 0 : 100)
          showOsd(volume > 0 ? '静音' : '音量 100%')
          break
        case 'Escape':
          if (panel === 'members') setPanel(null)
          else if (full) toggleFull()
          else if (confirmLeave) setConfirmLeave(false)
          break
      }
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [page, panel, full, pos, dur, volume, confirmLeave])

  const openLogs = async () => {
    setLogs(await GetLogs().catch(() => ''))
    setPanel('logs')
  }

  const checkServer = async () => {
    setServerCheck('检测中…')
    try {
      const r: any = await PingServer(server)
      setServerCheck(r?.message || (r?.ok ? '连接正常' : '连接失败'))
    } catch (e: any) {
      setServerCheck(String(e))
    }
  }

  const otherDur = useMemo(() => {
    return members.some((m) => m.duration && dur > 0 && Math.abs(m.duration - dur) > 2)
  }, [members, dur])

  // Issue #18：房间级片源一致性状态（与服务端 refReadyForPlay、Go 侧 playBlockReason 同口径）。
  // 判定逻辑统一在 verify.ts（node --test 直接覆盖），这里只做 React 状态适配。
  const me = (myName || name).trim()
  const verifyState = useMemo(
    () => ({ host, verifyMode: (verifyMode === 'lenient' ? 'lenient' : 'strict') as VerifyMode, refFile, refDuration, refHash, members, myName: me, videoEpoch, refSwitcher }),
    [host, verifyMode, refFile, refDuration, refHash, members, me, videoEpoch, refSwitcher],
  )
  const roomHasRef = refHash !== '' || refDuration > 0
  const badMembers = useMemo(() => verifyBadMembers(verifyState), [verifyState])
  const playBlocked = badMembers.length > 0
  const selfMismatch = verifySelfMismatched(verifyState)
  // Issue #16：自己是否在"等待重新选片"（换片后 pending / mismatch）→ 按钮文案随之变化
  const switchWaiting = isSwitchWaiting(verifyState)
  const switchLabel = switchActionLabel(verifyState)
  const isSwitcher = refSwitcher !== '' && refSwitcher === me
  // 换片通知横幅：自己已经重新选片对齐（ok）后就该自动消失
  const switchBannerVisible = switchNotice !== null && switchWaiting
  const modeLabel = verifyModeLabel(verifyState.verifyMode)
  const isHost = verifyIsHost(verifyState)
  const badSummary = badMembers.map((m) => `${m.name}（${memberMatch(m) === 'mismatch' ? '不一致' : '待校验'}）`).join('、')
  const blockReason = verifyPlayBlockReason(verifyState)

  const noticeBar = (
    <div className="notices">
      {notices.map((n) => (
        <div key={n.id} className={`notice ${n.kind}`}>
          {n.kind === 'info' ? <IconCheck size={16} /> : <IconAlert size={16} />}
          <span>{n.text}</span>
        </div>
      ))}
    </div>
  )

  if (page === 'home') {
    return (
      <div className="app">
        <TopBar onSettings={() => setPanel('settings')} onLogs={openLogs} />
        <div className="home">
          <div className="hero">
            <h1>和朋友，看同一时刻。</h1>
            <p>本地视频不上传，只同步播放控制。</p>
          </div>

          <label className="field narrow">
            <span className="label">昵称</span>
            <input className="input" value={name} placeholder="房间里显示的名字"
              onChange={(e) => setName(e.target.value)} maxLength={16} />
          </label>

          <div className="entry-row">
            <button className="entry-card" onClick={() => { setError(''); setPage('create') }}>
              <IconPlus size={22} />
              <span className="entry-title">创建房间</span>
              <span className="entry-sub">选择视频并邀请朋友</span>
            </button>
            <button className="entry-card" onClick={() => { setError(''); setPage('join') }}>
              <IconArrowRight size={22} />
              <span className="entry-title">加入房间</span>
              <span className="entry-sub">输入朋友的房间码</span>
            </button>
          </div>

          <div className="server-line">
            <span className={server && !isLoopback(server) ? 'ok' : 'warn'}>
              {server ? `服务器 ${server}` : '未配置服务器地址'}
            </span>
            <button className="link" onClick={() => setPanel('settings')}>高级设置</button>
          </div>
          {isLoopback(server) && (
            <div className="error-line">
              这是本机回环地址：只有这台电脑能连，朋友永远接不上。请改成服务器的公网地址（形如 1.2.3.4:8995）。
            </div>
          )}
          {error && <div className="error-line">{error}</div>}
        </div>
        {noticeBar}
        {panel === 'settings' && (
          <SettingsPanel
            server={server} setServer={setServer} name={name} setName={setName}
            check={serverCheck} onCheck={checkServer} version={version}
            onClose={() => setPanel(null)}
            onSave={async () => { await SaveConfig({ server, name } as any); setPanel(null); toast('设置已保存') }}
            voiceBody={voiceSettingsBody}
            alwaysOnTop={alwaysOnTop} onToggleAlwaysOnTop={(v) => { void toggleAlwaysOnTop(v) }}
            closeToTray={closeToTray} onToggleCloseToTray={(v) => { void toggleCloseToTray(v) }}
          />
        )}
        {panel === 'logs' && <LogsPanel logs={logs} onClose={() => setPanel(null)} onClear={async () => { await ClearLogs(); setLogs(''); toast('日志已清空') }} />}
      </div>
    )
  }

  if (page === 'create' || page === 'join') {
    const isJoin = page === 'join'
    // issue #17：输入框里的「规范化后房间名」与它的校验结果（两者规则与服务端一致）
    const roomValue = normalizeRoomCode(isJoin ? roomInput : customRoom)
    const roomLen = roomCodeLength(roomValue)
    const roomHint = roomValue ? validateRoomCode(roomValue) : null
    return (
      <div className="app">
        <TopBar onSettings={() => setPanel('settings')} onLogs={openLogs} />
        <div className="form-page">
          <button className="back" onClick={() => { setPage('home'); setError('') }}>
            <IconBack size={18} /> 返回
          </button>
          <h2>{isJoin ? '加入房间' : '创建房间'}</h2>

          {isJoin ? (
            <label className="field">
              <span className="label">
                房间名 <em>*</em>
                <span className="dim room-count">{roomLen}/{MAX_ROOM_CODE_LEN}</span>
              </span>
              <input
                className={`input code-input ${roomHint ? 'input-warn' : ''}`}
                value={roomInput}
                placeholder="输入朋友的房间名"
                autoComplete="off"
                spellCheck={false}
                onChange={(e) => onRoomCodeChange(e.target.value, roomIme.current, setRoomInput)}
                onCompositionStart={() => onRoomCodeCompositionStart(roomIme.current)}
                onCompositionEnd={(e) => onRoomCodeCompositionEnd(e.currentTarget.value, roomIme.current, setRoomInput)}
              />
              <span className={`room-hint ${roomHint ? 'room-hint-error' : ''}`}>
                {roomHint || '中文、英文或数字，最多 6 个字符；英文不区分大小写'}
              </span>
            </label>
          ) : (
            <label className="field">
              <span className="label">
                自定义房间名（选填，留空自动生成）
                <span className="dim room-count">{roomLen}/{MAX_ROOM_CODE_LEN}</span>
              </span>
              <input
                className={`input code-input ${roomHint ? 'input-warn' : ''}`}
                value={customRoom}
                placeholder="留空则自动生成房间码"
                autoComplete="off"
                spellCheck={false}
                onChange={(e) => onRoomCodeChange(e.target.value, customRoomIme.current, setCustomRoom)}
                onCompositionStart={() => onRoomCodeCompositionStart(customRoomIme.current)}
                onCompositionEnd={(e) => onRoomCodeCompositionEnd(e.currentTarget.value, customRoomIme.current, setCustomRoom)}
              />
              <span className={`room-hint ${roomHint ? 'room-hint-error' : ''}`}>
                {roomHint || '中文、英文或数字，最多 6 个字符；留空则由服务器随机生成 6 位房间码'}
              </span>
            </label>
          )}

          <div className="field">
            <span className="label">本地视频 <em>*</em></span>
            <button className={`dropzone ${video ? 'has-file' : ''}`} onClick={pickVideo}>
              {video ? (
                <>
                  <IconFilm size={20} />
                  <span className="file-name">{video.name}</span>
                  <span className="file-meta">{fmtSize(video.size)}</span>
                  <span className="file-change">重新选择</span>
                </>
              ) : (
                <>
                  <IconFilm size={22} />
                  <span>点击选择视频文件</span>
                  <span className="dim">支持 mpv 可播放的本地格式</span>
                </>
              )}
            </button>
          </div>

          <label className="field">
            <span className="label">昵称 <em>*</em></span>
            <input className="input" value={name} onChange={(e) => setName(e.target.value)} maxLength={16} />
          </label>

          <label className="field">
            <span className="label">房间密码 <span className="dim">（可选）</span></span>
            <input className="input" value={password} placeholder="不填则凭房间码即可进入"
              onChange={(e) => setPassword(e.target.value)} maxLength={16} />
          </label>

          {error && (
            <div className="error-box">
              <IconAlert size={16} />
              <span className="error-text">{error}</span>
              {conn === 'disconnected' && (
                // 进房被服务器拒绝（房间已存在 / 房间不存在 / 房间名非法 / 密码错误…）：
                // 给一个明确的「修改后重新进入」出口，而不是只能再点一次按钮硬试。
                <button className="btn sm error-action" onClick={() => { setError(''); setConn('idle') }}>
                  重新输入
                </button>
              )}
            </div>
          )}

          <div className="form-actions">
            <button className="btn primary lg" disabled={busy} onClick={isJoin ? doJoin : doCreate}>
              {busy ? '连接中…' : isJoin ? '加入并同步' : '创建并开始观看'}
            </button>
          </div>
        </div>
        {noticeBar}
        {panel === 'settings' && (
          <SettingsPanel
            server={server} setServer={setServer} name={name} setName={setName}
            check={serverCheck} onCheck={checkServer} version={version}
            onClose={() => setPanel(null)}
            onSave={async () => { await SaveConfig({ server, name } as any); setPanel(null); toast('设置已保存') }}
            voiceBody={voiceSettingsBody}
            alwaysOnTop={alwaysOnTop} onToggleAlwaysOnTop={(v) => { void toggleAlwaysOnTop(v) }}
            closeToTray={closeToTray} onToggleCloseToTray={(v) => { void toggleCloseToTray(v) }}
          />
        )}
        {panel === 'logs' && <LogsPanel logs={logs} onClose={() => setPanel(null)} onClear={async () => { await ClearLogs(); setLogs(''); toast('日志已清空') }} />}
      </div>
    )
  }

  const showPanel = panel === 'members'
  const connLabel = conn === 'connected' ? '已连接' : conn === 'reconnecting' ? '重连中…' : conn === 'connecting' ? '连接中' : '已断开'
  return (
    <div className={`app player ${full ? 'is-full' : ''} ${ctrlVisible ? '' : 'hide-ctrl'} ${cursorHidden ? 'hide-cursor' : ''}`}>
      <div className={`stage ${showPanel ? 'with-panel' : ''}`}>
        <div className="video-wrap clickable" ref={videoRef}
          onClick={onSurfaceClick}
          onDoubleClick={onSurfaceDoubleClick}>
          <div className="video-area" />
        </div>

        {osd && <div className="osd mono">{osd}</div>}

        {/* Issue #18：片源校验未通过 —— 不可能被忽略的阻断横幅（参考片源 / 不一致成员 / 当前模式 / 解决指引） */}
        {playBlocked && (
          <div className="mismatch-banner" role="alert" data-verify="banner">
            <div className="mismatch-icon"><IconAlert size={22} /></div>
            <div className="mismatch-main">
              <div className="mismatch-title">片源校验未通过，播放已暂停 / 已拦截</div>
              <div className="mismatch-line">
                房间参考片源：<b className="mono">{refFile || '（未命名）'}</b>
                {refDuration > 0 && <span className="dim"> · {fmtTime(refDuration)}</span>}
                <span className="mismatch-mode">当前模式：{modeLabel}</span>
              </div>
              <div className="mismatch-line">
                不一致 / 待校验成员：
                {badMembers.map((m) => (
                  <span key={m.name} className={`mismatch-chip ${memberMatch(m)}`}>
                    {m.name}（{memberMatch(m) === 'mismatch' ? '不一致' : '待校验'}）
                    {m.file ? ` · ${m.file}` : ''}
                  </span>
                ))}
              </div>
              <div className="mismatch-hint">
                {selfMismatch
                  ? '你选择的视频与房间参考片源不一致：请重新选择与房主相同的视频，'
                  : '有成员的视频与房间参考片源不一致：请让其重新选择与房主相同的视频，'}
                {isHost
                  ? '或点击右侧「切换为仅校验时长」。'
                  : '或请房主切换为「仅校验时长」。'}
              </div>
              <div className="mismatch-actions">
                {/* Issue #16：直接「选择匹配视频 / 切换视频」——Go 侧按决策只发 fileInfo 对齐或 switchVideo，
                    绝不断开房间 / 语音 */}
                <button className="btn sm primary" data-switch="banner"
                  title="重新选择本地视频，不会离开房间，语音不断开"
                  onClick={() => { void switchVideo() }}>
                  <IconFilm size={14} /> {switchLabel}
                </button>
                {!selfMismatch && (
                  <button className="icon-btn" title="重新选择本地视频"
                    onClick={pickVideo}>
                    <IconFilm size={16} />
                  </button>
                )}
                {isHost && verifyMode !== 'lenient' && (
                  <button className="btn sm primary" data-verify="banner-lenient"
                    onClick={() => { void changeVerifyMode('lenient') }}>
                    切换为仅校验时长
                  </button>
                )}
                {isHost && verifyMode === 'lenient' && (
                  <button className="btn sm" data-verify="banner-strict"
                    onClick={() => { void changeVerifyMode('strict') }}>
                    切回严格校验（哈希）
                  </button>
                )}
              </div>
            </div>
          </div>
        )}
        {/* Issue #16：别人发起了房内换片——别人选好的新视频你本地不一定有，这里明确告知并引导选片（语音不断开） */}
        {!playBlocked && switchBannerVisible && switchNotice && (
          <div className="mismatch-banner soft switch-banner" role="alert" data-switch="notice">
            <div className="mismatch-icon"><IconFilm size={22} /></div>
            <div className="mismatch-main">
              <div className="mismatch-title">房间切换了新视频</div>
              <div className="mismatch-line">
                <b>{switchNotice.operator}</b> 切换了新视频
                {switchNotice.file ? <>「<b className="mono">{switchNotice.file}</b>」</> : ''}，请选择对应本地视频（语音保持不断开）
              </div>
              <div className="mismatch-actions">
                <button className="btn sm primary" data-switch="notice-btn"
                  onClick={() => { void switchVideo() }}>
                  <IconFilm size={14} /> {switchLabel}
                </button>
              </div>
            </div>
          </div>
        )}
        {!playBlocked && mismatchNotice && (
          <div className="mismatch-banner soft" role="alert" data-verify="notice">
            <div className="mismatch-icon"><IconAlert size={20} /></div>
            <div className="mismatch-main">
              <div className="mismatch-title">片源校验提示</div>
              <div className="mismatch-line">{mismatchNotice}</div>
            </div>
            <button className="btn sm" onClick={() => setMismatchNotice('')}>知道了</button>
          </div>
        )}

        <div className="overlay top"
          onMouseEnter={() => setHoverUi(true)}
          onMouseLeave={() => setHoverUi(false)}>
          <div className="title-line">
            <span className="film-name">{video?.name || '本地视频'}</span>
            <button className="room-chip" onClick={() => { CopyText(room); toast(`房间码 ${room} 已复制`) }}>
              <span className="mono">{room}</span>
              <IconCopy size={14} />
            </button>
            <span className={`conn-chip ${conn}`} title={server ? `服务器 ${server}` : '未配置服务器'}>
              <i /> {connLabel}
            </span>
            {server && (
              <span className={`srv-chip mono ${isLoopback(server) ? 'warn' : ''}`}
                title={isLoopback(server) ? '这是本机回环地址，朋友连不上；请改成公网地址' : '当前服务器地址'}>
                {isLoopback(server) ? '仅本机 · ' : ''}{server}
              </span>
            )}
            <span className="dur-chip mono">{fmtTime(pos)} / {fmtTime(dur)}</span>
          </div>
          <div className="top-actions">
            {/* Issue #16：房内换片（不断开房间与语音）——自己 ok / 是切换者时显示「切换视频」，
                换片后自己 pending/mismatch 时显示「选择匹配视频」 */}
            <button className="btn sm switch-btn" data-switch="header" title="在房间内换一部视频，不会离开房间，语音不断开"
              onClick={() => { void switchVideo() }}>
              <IconFilm size={14} /> {switchLabel}
            </button>
            {/* issue #9：播放期间一键置顶（状态落盘，重启沿用） */}
            <button className={`icon-btn ${alwaysOnTop ? 'on' : ''}`}
              data-window="always-on-top"
              title={alwaysOnTop ? '取消置顶' : '窗口置顶（始终在最前）'}
              aria-pressed={alwaysOnTop}
              onClick={() => { void toggleAlwaysOnTop(!alwaysOnTop) }}>
              <IconPin size={18} />
            </button>
            <button className={`icon-btn ${otherDur || playBlocked ? 'has-warn' : ''}`}
              title={playBlocked ? '片源校验未通过（有成员视频不一致）' : otherDur ? '有成员片源时长不一致' : '成员'}
              onClick={() => setPanel(showPanel ? null : 'members')}>
              <IconUsers size={18} />
              {(otherDur || playBlocked) && <i className="warn-dot" />}
            </button>
            {/* 播放中也要能开设置（ducking 开关 / 设备下拉在这里才可达）：
                只切面板，不暂停、不离房、不断语音 */}
            <button className="icon-btn" title="设置"
              onClick={() => setPanel(panel === 'settings' ? null : 'settings')}>
              <IconSettings size={18} />
            </button>
            <button className="icon-btn" title={full ? '退出全屏' : '全屏'} onClick={toggleFull}>
              {full ? <IconExitFullscreen size={18} /> : <IconFullscreen size={18} />}
            </button>
          </div>
        </div>

        {showPanel && (
          <aside className="members">
            <div className="members-head">
              <span>房间成员</span>
              <span className="count">{members.length}/5</span>
              <button className="icon-btn" onClick={() => setPanel(null)}><IconClose size={16} /></button>
            </div>
            <div className="members-body">
              {members.length === 0 && <div className="empty">还没有成员信息</div>}
              {members.map((m) => {
                const mm = memberMatch(m)
                const hostRow = isHostMember(m, host)
                return (
                  <div className={`member ${roomHasRef ? `match-${mm}` : ''}`} key={m.name}>
                    <div className="member-row">
                      <span className={`dot ${stateDot(m.state)}`} />
                      <span className="member-name">{m.name}</span>
                      {hostRow && <span className="host-badge" data-verify="host-badge">房主</span>}
                      {roomHasRef && (
                        <span className={`match-badge ${mm}`} data-verify="match-badge" title={
                          mm === 'ok' ? '与房间参考片源一致' : mm === 'mismatch' ? '与房间参考片源不一致' : '片源尚未校验/未上报'
                        }>
                          {mm === 'ok' ? '✓ 一致' : mm === 'mismatch' ? '✗ 不一致' : '… 待校验'}
                        </span>
                      )}
                    </div>
                    {m.file && (
                      <div className="member-file" title={m.file}>
                        <IconFilm size={12} /> {m.file}
                      </div>
                    )}
                    <div className="member-meta">
                      {stateCn(m.state)}{m.duration ? ` · ${fmtTime(m.duration)}` : ''}
                      {m.size ? ` · ${fmtSize(m.size)}` : ''}
                    </div>
                    {m.duration && dur > 0 && Math.abs(m.duration - dur) > 2 && (
                      <div className="member-warn"><IconAlert size={13} /> 时长与你不一致</div>
                    )}
                  </div>
                )
              })}
            </div>
            {/* Issue #18：房主切换校验模式（严格校验（哈希） / 仅校验时长） */}
            {isHost && (
              <div className="verify-mode" data-verify="mode-switch">
                <div className="verify-mode-head">
                  <span>片源校验模式</span>
                  <span className="dim small">仅房主可修改</span>
                </div>
                <div className="verify-mode-switch">
                  <button
                    className={`verify-opt ${verifyMode === 'strict' ? 'on' : ''}`}
                    data-verify="mode-strict"
                    title="严格校验：比对视频 Quick Hash（更安全）"
                    onClick={() => { if (verifyMode !== 'strict') void changeVerifyMode('strict') }}>
                    严格校验（哈希）
                  </button>
                  <button
                    className={`verify-opt ${verifyMode === 'lenient' ? 'on' : ''}`}
                    data-verify="mode-lenient"
                    title="仅校验时长：时长相差 2 秒内视为一致（不比对哈希）"
                    onClick={() => { if (verifyMode !== 'lenient') void changeVerifyMode('lenient') }}>
                    仅校验时长
                  </button>
                </div>
                {verifyMode === 'strict' && (
                  <div className="verify-mode-hint">严格校验会比对视频哈希；不同片源无法一起播放。切到「仅校验时长」可放宽。</div>
                )}
              </div>
            )}
            {playBlocked && (
              <div className="members-tip danger">片源校验未通过：{badSummary}，播放已拦截</div>
            )}
            {!playBlocked && otherDur && <div className="members-tip">有成员片源时长不一致，可能越看越歪</div>}

            {/* 语音区：§5.4 成员面板「列表 → 语音 → 服务器」；不可用时整段不占位。
                issue #6：「语音开关」与「语音通话音量」已合并成同一个控件（VoiceCallControl），
                不再是一个开关在控制条、一个滑杆埋在成员面板的两处分散布局。 */}
            {vis.gain && (
              <div className="voice-gain" data-voice="gain">
                <VoiceCallControl
                  muted={voice.remoteMuted}
                  gainPct={voice.gainPct}
                  lastGainPct={lastVoiceGain.current}
                  onToggleMuted={voice.toggleRemoteMuted}
                  onGainChange={voice.setGainPct}
                />
              </div>
            )}
            {vis.notice && (
              <div className="voice-notice" data-voice="notice">
                <IconAlert size={13} /> 当前环境无法使用麦克风，仅可听
              </div>
            )}

            <div className="members-foot">
              <span className="dim small">服务器</span>
              <span className={`mono small ${isLoopback(server) ? 'warn-text' : ''}`}>{server || '未配置'}</span>
              {isLoopback(server) && <span className="members-tip danger">回环地址只有本机能连，朋友连不上</span>}
            </div>
          </aside>
        )}

        <div className="overlay bottom"
          onMouseEnter={() => setHoverUi(true)}
          onMouseLeave={() => setHoverUi(false)}>
          {error && (
            <div className="blocking">
              <IconAlert size={18} />
              <span>{error}</span>
              <button className="btn sm" onClick={() => setError('')}>知道了</button>
            </div>
          )}
          <div className="ctrlbar">
            <button className={`play-btn ${playBlocked && paused ? 'blocked' : ''}`}
              data-verify="play-btn"
              onClick={toggle}
              title={playBlocked && paused ? '片源校验未通过，无法播放（点击查看原因）' : paused ? '播放' : '暂停'}>
              {paused ? <IconPlay size={20} /> : <IconPause size={20} />}
            </button>
            {/* §5.4 第 2/3 位：−10s / +10s。走 nudgeSeek，沿用"连按累积 + 260ms 防抖 + 上报 seek"的既有语义 */}
            <button className="icon-btn" title="快退 10 秒" onClick={() => nudgeSeek(-10)}>
              <IconRewind10 size={18} />
            </button>
            <button className="icon-btn" title="快进 10 秒" onClick={() => nudgeSeek(10)}>
              <IconForward10 size={18} />
            </button>
            <span className="time mono">{fmtTime(pos)}</span>
            <input
              className="scrub" type="range" min={0} max={dur > 0 ? dur : 1} step={0.2}
              value={Math.min(pos, dur || 1)}
              onChange={(e) => { setScrubbing(true); setPos(Number(e.currentTarget.value)) }}
              onPointerUp={(e) => {
                // 直接用控件自己的值，不依赖上一次 setPos 的渲染结果
                const v = Number(e.currentTarget.value)
                setScrubbing(false)
                doSeek(v)
                e.currentTarget.blur() // 拖完交还焦点，空格/方向键继续走全局快捷键
              }}
              onKeyUp={(e) => { if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') doSeek(Number(e.currentTarget.value)) }}
            />
            <span className="time mono dim">{fmtTime(dur)}</span>

            <div className="rate-group">
              {[0.5, 1, 1.5, 2].map((r) => (
                <button key={r} className={`chip ${rate === r ? 'on' : ''}`} onClick={() => changeRate(r)}>
                  {r}×
                </button>
              ))}
            </div>

            {/* 语音：§5.4 第 8/9 位（倍速之后、影片音量之前）；不可用时整段不渲染，不留空槽 */}
            {vis.mic && (
              <button
                className={`icon-btn voice-btn ${voice.micOn ? 'on' : ''} ${voice.state === 'connecting' ? 'pulse' : ''}`}
                data-voice="mic"
                title={!voice.micAvailable ? '当前环境无法使用麦克风，仅可听' : voice.micOn ? '关闭麦克风' : '打开麦克风'}
                aria-label={voice.micOn ? '关闭麦克风' : '打开麦克风'}
                disabled={!voice.micAvailable}
                onClick={() => { void voice.toggleMic() }}>
                {voice.micOn ? <IconMic size={18} /> : <IconMicOff size={18} />}
              </button>
            )}
            {vis.mute && (
              <button
                className={`icon-btn voice-btn ${voice.remoteMuted ? 'on danger' : ''}`}
                data-voice="mute"
                title={voice.remoteMuted ? '恢复对方语音' : '静音对方语音'}
                aria-label={voice.remoteMuted ? '恢复对方语音' : '静音对方语音'}
                onClick={() => voice.toggleRemoteMuted()}>
                <IconSpeakerSlash size={18} />
              </button>
            )}

            <div className="vol">
              <button className="icon-btn" title="静音 (M)" onClick={() => nudgeVolume(volume > 0 ? -volume : 100)}>
                {volume > 0 ? <IconVolume size={18} /> : <IconMute size={18} />}
              </button>
              <input className="vol-slider" type="range" min={0} max={100} value={volume}
                onChange={(e) => changeVolume(Number(e.currentTarget.value))}
                onPointerUp={(e) => e.currentTarget.blur()} />
            </div>

            {/* §5.4 第 11 位：全屏（顶栏那颗保留，控制条这颗是给"手不离控制条"的场景） */}
            <button className="icon-btn" title={full ? '退出全屏' : '全屏 (F)'} onClick={toggleFull}>
              {full ? <IconExitFullscreen size={18} /> : <IconFullscreen size={18} />}
            </button>

            <button className="btn ghost sm" onClick={() => setConfirmLeave(true)}>离开</button>
          </div>
        </div>

      </div>

      {noticeBar}

      {joinWarn && (
        <div className="modal-mask">
          <div className="modal" onClick={(e) => e.stopPropagation()}>
            <h3>没有加入朋友的房间</h3>
            <p>
              房间码 <b className="mono">{joinWarn.room}</b> 在服务器 <b className="mono">{joinWarn.server}</b> 上并不存在，
              服务器替你新建了一个同码的空房间。所以现在房间里只有你一个人，朋友的操作你也收不到。
            </p>
            <p className="hint-line">常见原因：① 房间码打错或已被回收（空房 15 分钟后失效）；② 你和朋友填的服务器地址不是同一台。</p>
            <div className="modal-actions">
              <button className="btn" onClick={() => setJoinWarn(null)}>我知道，先留在这里</button>
              <button className="btn primary" onClick={async () => {
                setJoinWarn(null)
                await LeaveRoom().catch(() => { })
                setPage('join')
                setRoom('')
                setMembers([])
                setConn('idle')
              }}>返回重新输入</button>
            </div>
          </div>
        </div>
      )}

      {confirmLeave && (
        <div className="modal-mask" onClick={() => setConfirmLeave(false)}>
          <div className="modal" onClick={(e) => e.stopPropagation()}>
            <h3>离开房间？</h3>
            <p>只退出当前房间，不会删除本地视频。</p>
            <div className="modal-actions">
              <button className="btn" onClick={() => setConfirmLeave(false)}>继续看</button>
              <button className="btn danger" onClick={leave}>离开</button>
            </div>
          </div>
        </div>
      )}

      {panel === 'settings' && (
        <SettingsPanel
          server={server} setServer={setServer} name={name} setName={setName}
          check={serverCheck} onCheck={checkServer} version={version}
          onClose={() => setPanel(null)}
          onSave={async () => { await SaveConfig({ server, name } as any); setPanel(null); toast('设置已保存') }}
          voiceBody={voiceSettingsBody}
          alwaysOnTop={alwaysOnTop} onToggleAlwaysOnTop={(v) => { void toggleAlwaysOnTop(v) }}
          closeToTray={closeToTray} onToggleCloseToTray={(v) => { void toggleCloseToTray(v) }}
        />
      )}
      {panel === 'logs' && <LogsPanel logs={logs} onClose={() => setPanel(null)} onClear={async () => { await ClearLogs(); setLogs(''); toast('日志已清空') }} />}
    </div>
  )
}

// ---------- 通用组件 ----------

function TopBar({ onSettings, onLogs }: { onSettings: () => void; onLogs: () => void }) {
  return (
    <header className="topbar">
      <div className="brand"><span className="brand-dot" /> 一起看 · SyncWatch</div>
      <div className="topbar-actions">
        <button className="icon-btn" title="设置" onClick={onSettings}><IconSettings size={18} /></button>
        <button className="icon-btn" title="运行日志" onClick={onLogs}><IconLog size={18} /></button>
      </div>
    </header>
  )
}

function SettingsPanel(props: {
  server: string; setServer: (s: string) => void
  name: string; setName: (s: string) => void
  check: string; onCheck: () => void
  version?: string
  onClose: () => void; onSave: () => void
  /** v1.0 语音分区：T08 先立骨架，控件由 T06（ducking）/ T07（设备）填入 */
  voiceBody?: ReactNode
  /** issue #9：窗口置顶开关（立即生效 + 落盘） */
  alwaysOnTop: boolean
  onToggleAlwaysOnTop: (on: boolean) => void
  /** issue #10：关窗是否最小化到托盘（立即生效 + 落盘） */
  closeToTray: boolean
  onToggleCloseToTray: (on: boolean) => void
}) {
  const loopback = isLoopback(props.server)
  return (
    <div className="drawer-mask" onClick={props.onClose}>
      <div className="drawer" onClick={(e) => e.stopPropagation()}>
        <div className="drawer-head">
          <span>设置</span>
          <button className="icon-btn" onClick={props.onClose}><IconClose size={16} /></button>
        </div>
        <div className="drawer-body">
          <label className="field">
            <span className="label">服务器地址</span>
            <input className={`input mono ${loopback ? 'input-warn' : ''}`} value={props.server} placeholder="例如 1.2.3.4:8995"
              onChange={(e) => props.setServer(e.target.value)} />
          </label>
          <div className="row-between">
            <span className="dim small">填你自己的同步服务器，端口默认 8995</span>
            <button className="btn sm" onClick={props.onCheck}>测试连接</button>
          </div>
          {props.check && <div className="hint">{props.check}</div>}
          {loopback && (
            <div className="error-box">
              <IconAlert size={16} />
              <span>
                <b>{props.server}</b> 是本机回环地址，只有这台电脑能连。
                和朋友一起看时，必须填服务器的公网地址（形如 <code>1.2.3.4:8995</code>），
                否则你俩各自连着自己的服务器，界面都显示"已连接"，但互相看不到、操作也传不过去。
              </span>
            </div>
          )}

          <label className="field">
            <span className="label">默认昵称</span>
            <input className="input" value={props.name} onChange={(e) => props.setName(e.target.value)} maxLength={16} />
          </label>

          {/* 语音分区：**整段门控**（voiceBody 为 null 时连外壳都不渲染）——
              PRD US-10 AC1：无语音能力时全部不出现，不允许留一个永远不生效的开关 */}
          {props.voiceBody != null && (
            <div className="settings-section" data-voice-settings>
              <div className="settings-section-head">语音</div>
              <div className="settings-section-body">
                {props.voiceBody}
              </div>
            </div>
          )}

          <div className="note">
            <IconLink size={15} />
            <span>播放器使用程序目录下的 <code>mpv\mpv.exe</code>；找不到时可用环境变量 <code>SYNCWATCH_MPV</code> 指定。</span>
          </div>

          {/* issue #9 / #10：窗口行为 —— 置顶与关窗最小化到托盘（都立即生效并写进配置） */}
          <div className="settings-section" data-window-settings>
            <div className="settings-section-head">窗口</div>
            <div className="settings-section-body">
              <div className="settings-row">
                <div className="settings-row-main">
                  <span className="settings-row-title">窗口置顶（始终在最前）</span>
                  <span className="dim small">播放时不被别的窗口遮住；状态会记住，下次启动沿用</span>
                </div>
                <label className="switch" data-window="always-on-top" title="窗口置顶">
                  <input
                    type="checkbox"
                    checked={props.alwaysOnTop}
                    onChange={(e) => props.onToggleAlwaysOnTop(e.currentTarget.checked)}
                  />
                  <span className="switch-track" />
                </label>
              </div>
              <div className="settings-row">
                <div className="settings-row-main">
                  <span className="settings-row-title">关闭窗口后最小化到托盘</span>
                  <span className="dim small">开启后点关闭不退出程序，仍在后台在线；从托盘菜单可彻底退出</span>
                </div>
                <label className="switch" data-window="close-to-tray" title="关闭窗口后最小化到托盘">
                  <input
                    type="checkbox"
                    checked={props.closeToTray}
                    onChange={(e) => props.onToggleCloseToTray(e.currentTarget.checked)}
                  />
                  <span className="switch-track" />
                </label>
              </div>
            </div>
          </div>

          <div className="note">
            <IconLink size={15} />
            <span>快捷键：空格播放/暂停 · ←/→ 快退快进 5 秒（按住 Shift 为 30 秒）· ↑/↓ 音量 · F 全屏 · M 静音。单击画面也能暂停/播放，双击全屏。</span>
          </div>
        </div>
        <div className="drawer-foot">
          <span className="dim small">{props.version}</span>
          <button className="btn primary" onClick={props.onSave}>保存</button>
        </div>
      </div>
    </div>
  )
}

function LogsPanel({ logs, onClose, onClear }: { logs: string; onClose: () => void; onClear: () => void }) {
  return (
    <div className="drawer-mask" onClick={onClose}>
      <div className="drawer wide" onClick={(e) => e.stopPropagation()}>
        <div className="drawer-head">
          <span>运行日志</span>
          <div className="row-gap">
            <button className="btn sm" onClick={() => navigator.clipboard?.writeText(logs)}>复制</button>
            <button className="btn sm" onClick={onClear}>清空</button>
            <button className="icon-btn" onClick={onClose}><IconClose size={16} /></button>
          </div>
        </div>
        <pre className="logs">{logs || '暂无日志'}</pre>
      </div>
    </div>
  )
}
