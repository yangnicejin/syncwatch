/**
 * useVoice —— 语音子系统的 React 适配层（T03）。
 *
 * 职责边界（刻意保持窄）：
 *   - 只做"配置 → 生命周期 → 暴露状态"的翻译，不碰 mpv、不碰同步、不改动播放状态；
 *   - 语音任何失败都只影响语音自己：置 `lastError` + 一次 toast，播放照旧（§3.3 / PRD §6）；
 *   - 可见性判断只有一处（`voiceUiVisible()`），App.tsx 里禁止再散落 `if (voiceCfg)`（§7.5）。
 *
 * 生命周期：
 *   room:joined(voiceUrl) → cfg →（page==='player'）→ VoiceSession.connect()
 *   page 回首页 / 离房 / room:joined 无 voiceUrl（US-10 AC3）→ disconnect() + 清 cfg
 */

import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { EventsOn } from '../wailsjs/runtime/runtime'
import { GetConfig, LogMsg, SaveConfig, VoiceConfig } from '../wailsjs/go/main/App'
import {
  VoiceSession,
  probeVoiceCapabilities,
  requestMicPermission,
  type VoiceCapabilities,
  type VoiceErrorCode,
  type VoiceState,
} from './voice'

export type VoiceCfg = { url: string; token: string }
export type ToastKind = 'info' | 'warn' | 'error'

/** §5.5 可见性表的唯一落地结构。 */
export interface VoiceUiVisibility {
  /** 控制条麦克风按钮 */
  mic: boolean
  /** 控制条「静音对方」按钮 */
  mute: boolean
  /** 成员面板「对方语音音量」滑杆 */
  gain: boolean
  /** 设置面板语音分区（T07 填控件；这里先给"该不该有这一段"） */
  devices: boolean
  /** 成员面板「当前环境无法使用麦克风，仅可听」常驻说明 */
  notice: boolean
  /** T07：麦克风下拉是否渲染 */
  micDevice: boolean
  /** T07：扬声器下拉是否渲染（setSinkId 不可用时不渲染，Q2） */
  speakerDevice: boolean
}

export interface UseVoiceOptions {
  /** 是否处于播放页（false 时一律断开，避免离开房间还在占用麦克风） */
  active: boolean
  toast: (text: string, kind?: ToastKind) => void
}

export interface UseVoiceApi {
  cfg: VoiceCfg | null
  state: VoiceState
  micAvailable: boolean
  micOn: boolean
  remoteMuted: boolean
  gainPct: number
  /** 最近一次错误码，'' 表示没有错误 */
  lastError: VoiceErrorCode | ''
  caps: VoiceCapabilities
  /** 唯一可见性出口 */
  voiceUiVisible: () => VoiceUiVisibility
  toggleMic: () => Promise<void>
  toggleRemoteMuted: () => void
  setGainPct: (pct: number) => void
  /** T07 的「重试麦克风」入口也复用它 */
  retryMic: () => Promise<boolean>
  /** T06 ducking 用：订阅本地麦克风电平（0..1，≈50ms），返回注销函数 */
  subscribeLevel: (cb: (rms: number) => void) => () => void
  /** T06/T07 读写会话（设备切换），无连接时为 null */
  session: () => VoiceSession | null
}

const GAIN_MIN = 0
const GAIN_MAX = 200
const GAIN_KEY_DEFAULT = 100
/** connect 卡住多久算失败（§T03：5s，不重试循环） */
const CONNECT_TIMEOUT_MS = 5000
/** 滑杆拖动时的落盘防抖（拖动期间只改内存，停手再写 config.json） */
const PERSIST_DEBOUNCE_MS = 400

const clampGain = (pct: number): number => {
  if (!Number.isFinite(pct)) return GAIN_KEY_DEFAULT
  return Math.max(GAIN_MIN, Math.min(GAIN_MAX, Math.round(pct)))
}

/** 是否"一个输入设备都没有"（用来区分 mic-denied 与 mic-notfound 的文案）。 */
async function hasNoInputDevice(): Promise<boolean> {
  try {
    const md: MediaDevices | undefined = typeof navigator !== 'undefined' ? navigator.mediaDevices : undefined
    if (!md?.enumerateDevices) return false
    const list = await md.enumerateDevices()
    return list.filter((d) => d.kind === 'audioinput').length === 0
  } catch {
    return false
  }
}

/** 纯函数版可见性：既给 hook 用，也方便单测/调试时直接调。 */export function computeVoiceVisibility(
  hasVoice: boolean,
  micAvailable: boolean,
  sinkIdSupported: boolean,
): VoiceUiVisibility {
  if (!hasVoice) {
    return {
      mic: false, mute: false, gain: false, devices: false, notice: false,
      micDevice: false, speakerDevice: false,
    }
  }
  return {
    mic: true,
    mute: true,
    gain: true,
    devices: true,
    // 麦克风不可用时按钮仍然渲染（disabled + title 说明），且必须常驻一行「仅可听」说明
    notice: !micAvailable,
    micDevice: micAvailable,
    speakerDevice: sinkIdSupported,
  }
}

export function useVoice(opts: UseVoiceOptions): UseVoiceApi {
  const { active, toast } = opts

  const [cfg, setCfg] = useState<VoiceCfg | null>(null)
  const [state, setState] = useState<VoiceState>('idle')
  const [micOn, setMicOn] = useState(false)
  const [remoteMuted, setRemoteMuted] = useState(false)
  const [gainPct, setGainPctState] = useState(GAIN_KEY_DEFAULT)
  const [lastError, setLastError] = useState<VoiceErrorCode | ''>('')
  const [caps, setCaps] = useState<VoiceCapabilities>(() => probeVoiceCapabilities())
  /** 麦克风是否可用于采集（环境能力 + 运行时失败都收敛到这里） */
  const [micAvailable, setMicAvailable] = useState<boolean>(() => probeVoiceCapabilities().mic)

  const sessionRef = useRef<VoiceSession | null>(null)
  const gainRef = useRef<number>(GAIN_KEY_DEFAULT)
  const mutedRef = useRef<boolean>(false)
  const levelCbs = useRef<Set<(rms: number) => void>>(new Set())
  const connectTimer = useRef<number>(0)
  const persistTimer = useRef<number>(0)
  const micNoticeShown = useRef<boolean>(false)
  const connectToastShown = useRef<boolean>(false)

  /* ---------------- 一次性提示 + 配置读取 ---------------- */

  useEffect(() => {
    setCaps(probeVoiceCapabilities())
    GetConfig()
      .then((c: any) => {
        if (typeof c?.voiceGainPct === 'number') {
          const g = clampGain(c.voiceGainPct)
          gainRef.current = g
          setGainPctState(g)
        }
      })
      .catch(() => undefined)
  }, [])

  // 迟挂载兜底：hook 在进房之后才挂载时，从 Go 侧取当前值（错过 room:joined 事件也不会永久无语音）
  useEffect(() => {
    VoiceConfig()
      .then((m: any) => {
        const url = String(m?.url ?? '')
        const token = String(m?.token ?? '')
        if (url && token) setCfg({ url, token })
      })
      .catch(() => undefined)
  }, [])

  // 「当前环境无法使用麦克风，仅可听」只弹一次（US-11 AC2）
  useEffect(() => {
    if (micAvailable || micNoticeShown.current) return
    micNoticeShown.current = true
    toast('当前环境无法使用麦克风，仅可听', 'warn')
    LogMsg('[voice] mic available=false (只能听)')
  }, [micAvailable, toast])

  /* ---------------- 会话创建 / 连接 ---------------- */

  /** 断开并释放当前会话（幂等）。 */
  const destroySession = useCallback(() => {
    window.clearTimeout(connectTimer.current)
    const s = sessionRef.current
    sessionRef.current = null
    if (s) {
      try {
        s.disconnect()
      } catch {
        /* disconnect 内部已兜底，这里再兜一层 */
      }
    }
    setMicOn(false)
    setState('idle')
  }, [])

  /* ---------------- 房间事件：配置来源（依赖 destroySession，故置于其后） ---------------- */

  useEffect(() => {
    const offJoined = EventsOn('room:joined', (d: any) => {
      const url = String(d?.voiceUrl ?? '')
      const token = String(d?.voiceToken ?? '')
      if (url && token) {
        setCfg({ url, token })
        return
      }
      // US-10 AC3：从有语音房间重连/换到无语音房间 —— 立即断开并清空，
      // 绝不能拿着上一间房的 token 继续连（那会连到别的房间去）。
      LogMsg('[voice] room:joined 无 voiceUrl → 断开语音并清空配置')
      setCfg(null)
      destroySession()
    })
    const offLeft = EventsOn('room:left', () => {
      setCfg(null)
      destroySession()
    })
    return () => {
      offJoined()
      offLeft()
    }
  }, [destroySession])

  const handleError = useCallback(
    (code: VoiceErrorCode, message: string) => {
      setLastError(code)
      LogMsg(`[voice] error code=${code} ${message}`)
      switch (code) {
        case 'mic-denied':
        case 'mic-unavailable':
          setMicAvailable(false)
          break
        case 'mic-notfound':
          setMicAvailable(false)
          break
        default:
          break
      }
      // 连接类错误只提示一次，避免重连抖动把界面刷成 toast 瀑布（PRD §6 降级原则 4）
      if ((code === 'connect-failed' || code === 'token-expired' || code === 'timeout') && !connectToastShown.current) {
        connectToastShown.current = true
        toast('语音连接失败，播放不受影响', 'warn')
      }
    },
    [toast],
  )

  const onState = useCallback(
    (next: VoiceState, reason?: string) => {
      setState(next)
      if (next === 'connecting') {
        window.clearTimeout(connectTimer.current)
        // 卡住 5s 视为失败：主动断开且不自动重试（避免无限重连把界面挂死）
        connectTimer.current = window.setTimeout(() => {
          const s = sessionRef.current
          if (s && s.state === 'connecting') {
            LogMsg('[voice] connect 超时 5s → 断开（不重试）')
            setState('disconnected')
            handleError('timeout', '语音连接超时')
            try {
              s.disconnect()
            } catch {
              /* 忽略 */
            }
          }
        }, CONNECT_TIMEOUT_MS)
        return
      }
      window.clearTimeout(connectTimer.current)
      if (next === 'connected') {
        connectToastShown.current = false // 下一次真断了还能再提示一次
      }
      if (reason) {
        LogMsg(`[voice] state=${next} reason=${reason}`)
      }
    },
    [handleError],
  )

  useEffect(() => {
    const wantVoice = active && Boolean(cfg?.url) && Boolean(cfg?.token)
    if (!wantVoice || !cfg) {
      destroySession()
      return
    }
    // 换房/换 token 一定重建会话：旧 Room 的身份与 token 都作废了
    destroySession()
    connectToastShown.current = false
    setLastError('')
    const s = new VoiceSession({
      url: cfg.url,
      token: cfg.token,
      gainPct: gainRef.current,
      remoteMuted: mutedRef.current,
      onState,
      onError: handleError,
      onRemoteAudio: (info) => {
        LogMsg(`[voice] remote ${info.subscribed ? 'subscribed' : 'unsubscribed'} name=${info.name}`)
      },
      onLevel: (rms) => {
        for (const cb of levelCbs.current) {
          try {
            cb(rms)
          } catch {
            /* 单个订阅者异常不影响采样 */
          }
        }
      },
    })
    sessionRef.current = s
    void s.connect()
    return () => {
      window.clearTimeout(connectTimer.current)
      if (sessionRef.current === s) {
        sessionRef.current = null
      }
      try {
        s.disconnect()
      } catch {
        /* 忽略 */
      }
    }
    // gainPct/remoteMuted 只作为初始值传入，不参与依赖，避免拖滑杆时重建连接
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [active, cfg?.url, cfg?.token])

  // 组件卸载时确保麦克风释放（退出应用不留一条活着的轨道）
  useEffect(() => destroySession, [destroySession])

  /* ---------------- 交互 ---------------- */

  const toggleMic = useCallback(async () => {
    const s = sessionRef.current
    if (!s) {
      toast('语音尚未连接', 'warn')
      return
    }
    if (micOn) {
      const ok = await s.setMicEnabled(false)
      if (ok) setMicOn(false)
      return
    }
    if (!micAvailable) {
      // 按钮此时是 disabled，正常点不到；保留兜底提示（仍只提示一次）
      if (!micNoticeShown.current) {
        micNoticeShown.current = true
        toast('当前环境无法使用麦克风，仅可听', 'warn')
      }
      return
    }
    // 先显式要一次权限：WebView2 的授权发生在 getUserMedia 那一刻，
    // 先要权限能给出明确失败原因（mic-denied / mic-notfound），而不是等 publish 报错。
    const allowed = await requestMicPermission()
    if (!allowed) {
      setMicAvailable(false)
      // requestMicPermission 只回布尔，这里用"有没有输入设备"区分两种文案（§7.3）
      const noDevice = await hasNoInputDevice()
      if (!micNoticeShown.current) {
        micNoticeShown.current = true
        toast(noDevice ? '未找到麦克风设备，仅可听' : '当前环境无法使用麦克风，仅可听', 'warn')
      }
      handleError(noDevice ? 'mic-notfound' : 'mic-denied', 'requestMicPermission=false')
      return
    }
    const ok = await s.setMicEnabled(true)
    if (ok) {
      setMicOn(true)
      setLastError('')
      toast('麦克风已开（外放，若对方听到回声请戴耳机）')
    }
  }, [micOn, micAvailable, toast, handleError])

  const toggleRemoteMuted = useCallback(() => {
    const next = !mutedRef.current
    mutedRef.current = next
    setRemoteMuted(next)
    sessionRef.current?.setRemoteMuted(next)
    toast(next ? '已静音对方语音' : '已恢复对方语音')
    LogMsg(`[voice] remote muted=${next}`)
  }, [toast])

  /** 把音量写进 config.json：必须先 GetConfig 合并，绝不能用局部对象覆盖 server/name/lastVideo。 */
  const persistGain = useCallback((pct: number) => {
    window.clearTimeout(persistTimer.current)
    persistTimer.current = window.setTimeout(() => {
      GetConfig()
        .then((c: any) => {
          const merged = {
            server: c?.server ?? '',
            name: c?.name ?? '',
            lastVideo: c?.lastVideo ?? '',
            voiceGainPct: pct,
          }
          return SaveConfig(merged as any)
        })
        .catch((e: any) => LogMsg('[voice] 保存语音音量失败: ' + String(e)))
    }, PERSIST_DEBOUNCE_MS)
  }, [])

  const setGainPct = useCallback(
    (pct: number) => {
      const g = clampGain(pct)
      gainRef.current = g
      setGainPctState(g)
      sessionRef.current?.setRemoteGain(g)
      persistGain(g)
    },
    [persistGain],
  )

  const retryMic = useCallback(async (): Promise<boolean> => {
    const ok = await requestMicPermission()
    if (!ok) {
      toast('当前环境无法使用麦克风，仅可听', 'warn')
      return false
    }
    setMicAvailable(true)
    micNoticeShown.current = false // 恢复后允许下一次真失败再提示
    return true
  }, [toast])

  const voiceUiVisible = useCallback(
    () => computeVoiceVisibility(Boolean(cfg?.url && cfg?.token), micAvailable, caps.speakerSelect),
    [cfg, micAvailable, caps.speakerSelect],
  )

  const subscribeLevel = useCallback((cb: (rms: number) => void) => {
    levelCbs.current.add(cb)
    return () => {
      levelCbs.current.delete(cb)
    }
  }, [])

  const session = useCallback(() => sessionRef.current, [])

  return useMemo(
    () => ({
      cfg,
      state,
      micAvailable,
      micOn,
      remoteMuted,
      gainPct,
      lastError,
      caps,
      voiceUiVisible,
      toggleMic,
      toggleRemoteMuted,
      setGainPct,
      retryMic,
      subscribeLevel,
      session,
    }),
    [
      cfg, state, micAvailable, micOn, remoteMuted, gainPct, lastError, caps,
      voiceUiVisible, toggleMic, toggleRemoteMuted, setGainPct, retryMic, subscribeLevel, session,
    ],
  )
}
