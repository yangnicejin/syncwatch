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
  SetRate,
  SetVideoRect,
  SetVolume,
  ShowVideoHost,
  ToggleFullscreen,
  TogglePlay,
} from '../wailsjs/go/main/App'
import { EventsOn } from '../wailsjs/runtime/runtime'
import {
  IconAlert, IconArrowRight, IconBack, IconCheck, IconClose, IconCopy,
  IconExitFullscreen, IconFilm, IconForward10, IconFullscreen, IconLink, IconLog,
  IconMic, IconMicOff, IconMute, IconPause, IconPlay, IconPlus, IconRewind10,
  IconSettings, IconSpeakerSlash, IconUsers, IconVolume,
} from './Icons'
import { useVoice } from './useVoice'
import { useDucking } from './useDucking'
import { listDevices, onDeviceChange, pickFallback, DEFAULT_DEVICE_ID } from './voice-devices'
import type { VoiceDeviceLists } from './voice-devices'

type Page = 'home' | 'create' | 'join' | 'player'
type Panel = null | 'members' | 'settings' | 'logs'

type Member = { name: string; state: string; file?: string; duration?: number; online: boolean }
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
  const [password, setPassword] = useState('')

  const [room, setRoom] = useState('')
  const [conn, setConn] = useState('idle')
  const [members, setMembers] = useState<Member[]>([])
  const [pos, setPos] = useState(0)
  const [dur, setDur] = useState(0)
  const [paused, setPaused] = useState(true)
  const [rate, setRate] = useState(1)
  const [volume, setVolume] = useState(100)
  const [full, setFull] = useState(false)
  const [scrubbing, setScrubbing] = useState(false)
  const [ctrlVisible, setCtrlVisible] = useState(true)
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

  const toast = useCallback((text: string, kind: Notice['kind'] = 'info') => {
    const id = ++noticeId.current
    setNotices((prev) => [...prev.slice(-3), { id, text, kind }])
    window.setTimeout(() => setNotices((prev) => prev.filter((n) => n.id !== id)), 4000)
  }, [])

  // 语音子系统的唯一入口（T03）。所有 UI 分支只读 voice.voiceUiVisible()，
  // 本文件不再出现 "if (voiceCfg)" 这类散落判断（§7.5）。
  const voice = useVoice({ active: page === 'player', toast })
  const vis = voice.voiceUiVisible()

  // 说话时压低影片音量（T06）：ducking 开关持久化在 config.ducking（缺省开）
  const [duckEnabled, setDuckEnabled] = useState(true)
  useEffect(() => {
    GetConfig().then((c: any) => {
      if (typeof c?.ducking === 'boolean') setDuckEnabled(c.ducking)
    }).catch(() => undefined)
  }, [])

  const duck = useDucking({
    enabled: duckEnabled,
    active: page === 'player',
    micOn: voice.micOn,
    paused,
    initialBase: volume,
    subscribeLevel: voice.subscribeLevel,
    // 唯一的下发出口：ducking 决定发 base 还是 round(base*0.3)
    apply: (v: number) => { SetVolume(v).catch(() => undefined) },
  })

  /* ---------- T07：语音设备（枚举 / 热插拔回退 / 重试麦克风） ---------- */

  const [micDeviceId, setMicDeviceId] = useState('')
  const [speakerDeviceId, setSpeakerDeviceId] = useState('')
  const [deviceLists, setDeviceLists] = useState<VoiceDeviceLists>(EMPTY_DEVICE_LISTS)
  const micDeviceRef = useRef('')
  const speakerDeviceRef = useRef('')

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
    const refresh = async (notify: boolean) => {
      const lists = await listDevices()
      if (!alive) return
      setDeviceLists(lists)

      const nextMic = pickFallback(micDeviceRef.current, lists.mics)
      if (nextMic !== micDeviceRef.current) {
        LogMsg(`[voice] device fallback mic ${micDeviceRef.current || 'default'}→default`)
        micDeviceRef.current = nextMic
        setMicDeviceId(nextMic)
        void saveVoiceConfig({ micDeviceId: nextMic })
        void voice.session()?.setMicDevice(nextMic)
        if (notify) toast('麦克风已断开，已切回系统默认', 'warn')
      }

      const nextSpeaker = pickFallback(speakerDeviceRef.current, lists.speakers)
      if (nextSpeaker !== speakerDeviceRef.current) {
        LogMsg(`[voice] device fallback speaker ${speakerDeviceRef.current || 'default'}→default`)
        speakerDeviceRef.current = nextSpeaker
        setSpeakerDeviceId(nextSpeaker)
        void saveVoiceConfig({ speakerDeviceId: nextSpeaker })
        void voice.session()?.setSpeakerDevice(nextSpeaker)
        if (notify) toast('扬声器已断开，已切回系统默认', 'warn')
      }
    }
    void refresh(false) // 启动时只回退不提示（避免开机弹提示，§3.6）
    const off = onDeviceChange(() => { void refresh(true) })
    return () => {
      alive = false
      off()
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [saveVoiceConfig, toast])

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
      // 设备列表也会随授权变化（label 从空变成真名），重列一次
      setDeviceLists(await listDevices())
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
          <span className="dim small">说话时影片音量降到 30%，安静约 1 秒后恢复</span>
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
          await CreateRoom(nm, '')
        } else if (d.room) {
          joinAttempt.current = d.room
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
    }).catch(() => { })
    GetState().then((s: any) => { if (s?.version) setVersion(String(s.version)) }).catch(() => { })
    EventsOn('host:error', (m: string) => setError(String(m)))
  }, [])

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

        if (d?.again) {
          // 断线重连回来的 hello：不要再说"已加入房间"
          toast(`已重新连上房间 ${code}`)
          joinAttempt.current = ''
          return
        }
        const asked = joinAttempt.current
        joinAttempt.current = ''
        if (asked && (d?.created || String(asked).toUpperCase() !== code)) {
          // 填了房间码，服务器却新建了房间 —— 说明这个码在**这台服务器**上不存在。
          // 房间码打错、房间已过期、或者两个人连的根本不是同一台服务器，都会走到这里。
          // 这种时候界面必须挡住用户，否则两边都显示"已连接"，却谁也看不到谁。
          setJoinWarn({ room: code, server })
        } else if (d?.created) {
          toast(`已创建房间 ${code}，把房间码发给朋友`)
        } else {
          toast(`已加入房间 ${code}`)
        }
      }),
      EventsOn('room:state', (d: any) => {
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
        if (Array.isArray(m)) setMembers(m)
      }),
      EventsOn('room:notice', (t: string) => toast(String(t))),
      EventsOn('room:error', (e: string) => {
        setBusy(false)
        setError(String(e))
        setConn('disconnected')
      }),
      EventsOn('room:reconnecting', () => setConn('reconnecting')),
      EventsOn('room:closed', () => {
        setConn('reconnecting')
        toast('与服务器的连接断开，正在重连…', 'warn')
      }),
      EventsOn('player:loaded', (v: any) => {
        if (v?.path) setVideo({ path: v.path, name: v.name, size: v.size })
      }),
      EventsOn('player:paused', (p: boolean) => setPaused(Boolean(p))),
      EventsOn('player:exited', () => toast('播放器已退出', 'warn')),
    ]
    return () => offs.forEach((off) => off())
  }, [roomInput, server, toast])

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
      } catch { /* 播放器尚未就绪 */ }
    }, 1000)
    return () => window.clearInterval(t)
  }, [page, scrubbing])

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

  // 全屏：鼠标静止 2 秒后隐藏控制条
  useEffect(() => {
    if (!full) {
      setCtrlVisible(true)
      return
    }
    const wake = () => {
      setCtrlVisible(true)
      window.clearTimeout(hideTimer.current)
      hideTimer.current = window.setTimeout(() => setCtrlVisible(false), 2000)
    }
    wake()
    window.addEventListener('mousemove', wake)
    window.addEventListener('keydown', wake)
    return () => {
      window.removeEventListener('mousemove', wake)
      window.removeEventListener('keydown', wake)
      window.clearTimeout(hideTimer.current)
    }
  }, [full])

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
    if (isLoopback(server)) {
      // 不阻断，但要让人知道：朋友连不上这台机器
      toast('服务器填的是本机回环地址，只有这台电脑能连', 'warn')
    }
    setBusy(true)
    joinAttempt.current = ''
    try {
      await SaveConfig({ server, name, lastVideo: video.path } as any)
      await CreateRoom(name.trim(), password)
    } catch (e: any) {
      setBusy(false)
      setError(String(e))
    }
  }

  const doJoin = async () => {
    setError('')
    if (!roomInput.trim()) { setError('请填写房间码'); return }
    if (!video) { setError('请先选择一部本地视频'); return }
    if (!name.trim()) { setError('请填写昵称'); return }
    if (isLoopback(server)) {
      toast('服务器填的是本机回环地址，朋友连不上这台电脑', 'warn')
    }
    setBusy(true)
    joinAttempt.current = roomInput.trim().toUpperCase()
    try {
      await SaveConfig({ server, name, lastVideo: video.path } as any)
      await JoinRoom(roomInput.trim(), name.trim(), password)
    } catch (e: any) {
      setBusy(false)
      setError(String(e))
    }
  }

  const toggle = async () => {
    try {
      const p = await TogglePlay()
      setPaused(Boolean(p))
    } catch (e: any) { toast(String(e), 'error') }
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
          />
        )}
        {panel === 'logs' && <LogsPanel logs={logs} onClose={() => setPanel(null)} onClear={async () => { await ClearLogs(); setLogs(''); toast('日志已清空') }} />}
      </div>
    )
  }

  if (page === 'create' || page === 'join') {
    const isJoin = page === 'join'
    return (
      <div className="app">
        <TopBar onSettings={() => setPanel('settings')} onLogs={openLogs} />
        <div className="form-page">
          <button className="back" onClick={() => { setPage('home'); setError('') }}>
            <IconBack size={18} /> 返回
          </button>
          <h2>{isJoin ? '加入房间' : '创建房间'}</h2>

          {isJoin && (
            <label className="field">
              <span className="label">房间码 <em>*</em></span>
              <input
                className="input code-input"
                value={roomInput}
                placeholder="例如 6ZJ46H"
                onChange={(e) => setRoomInput(e.target.value.toUpperCase().replace(/\s/g, ''))}
                maxLength={8}
              />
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

          {error && <div className="error-box"><IconAlert size={16} />{error}</div>}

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
          />
        )}
        {panel === 'logs' && <LogsPanel logs={logs} onClose={() => setPanel(null)} onClear={async () => { await ClearLogs(); setLogs(''); toast('日志已清空') }} />}
      </div>
    )
  }

  const showPanel = panel === 'members'
  const connLabel = conn === 'connected' ? '已连接' : conn === 'reconnecting' ? '重连中…' : conn === 'connecting' ? '连接中' : '已断开'
  return (
    <div className={`app player ${full ? 'is-full' : ''} ${ctrlVisible ? '' : 'hide-ctrl'}`}>
      <div className={`stage ${showPanel ? 'with-panel' : ''}`}>
        <div className="video-wrap clickable" ref={videoRef}
          onClick={onSurfaceClick}
          onDoubleClick={onSurfaceDoubleClick}>
          <div className="video-area" />
        </div>

        {osd && <div className="osd mono">{osd}</div>}

        <div className="overlay top">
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
            <button className={`icon-btn ${otherDur ? 'has-warn' : ''}`}
              title={otherDur ? '有成员片源时长不一致' : '成员'}
              onClick={() => setPanel(showPanel ? null : 'members')}>
              <IconUsers size={18} />
              {otherDur && <i className="warn-dot" />}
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
              {members.map((m) => (
                <div className="member" key={m.name}>
                  <div className="member-row">
                    <span className={`dot ${stateDot(m.state)}`} />
                    <span className="member-name">{m.name}</span>
                  </div>
                  <div className="member-meta">
                    {stateCn(m.state)}{m.duration ? ` · ${fmtTime(m.duration)}` : ''}
                  </div>
                  {m.duration && dur > 0 && Math.abs(m.duration - dur) > 2 && (
                    <div className="member-warn"><IconAlert size={13} /> 时长与你不一致</div>
                  )}
                </div>
              ))}
            </div>
            {otherDur && <div className="members-tip">有成员片源时长不一致，可能越看越歪</div>}

            {/* 语音区：§5.4 成员面板「列表 → 语音 → 服务器」；不可用时整段不占位 */}
            {vis.gain && (
              <div className="voice-gain" data-voice="gain">
                <div className="voice-gain-head">
                  <span>对方语音音量 {voice.gainPct}%</span>
                  {voice.remoteMuted && <span className="voice-gain-muted">已静音</span>}
                </div>
                <input
                  className="voice-gain-slider"
                  type="range"
                  min={0}
                  max={200}
                  step={10}
                  value={voice.gainPct}
                  onChange={(e) => voice.setGainPct(Number(e.currentTarget.value))}
                  aria-label="对方语音音量"
                />
                <div className="voice-gain-hint">只改本机播放音量，不改变对方麦克风</div>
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

        <div className="overlay bottom">
          {error && (
            <div className="blocking">
              <IconAlert size={18} />
              <span>{error}</span>
              <button className="btn sm" onClick={() => setError('')}>知道了</button>
            </div>
          )}
          <div className="ctrlbar">
            <button className="play-btn" onClick={toggle} title={paused ? '播放' : '暂停'}>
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
