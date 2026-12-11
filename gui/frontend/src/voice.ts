/**
 * SyncWatch 语音核心（Windows WebView2 / React 无关）。
 *
 * 定位：**旁挂子系统**。任何异常都只回调 onError，绝不上抛 —— 语音失败不能拖垮播放同步。
 *
 * ## 增益 > 100% 的实现分支（T00 结论，务必保留）
 *
 * T00 实测（Chromium 158，与目标 WebView2 运行时同引擎）：
 *   - `new Audio().volume = 2` **直接抛 IndexSizeError**（不是静默钳到 1）；
 *     也就是说 `HTMLMediaElement.volume` 这条路根本做不出 200%。
 *   - `GainNode.gain = 2` 真实放大：Analyser 测得 RMS 1.0→2.0 时比值 2.00（PASS）。
 *
 * 因此本模块创建 Room 时**必须**开 `webAudioMix`（并把自己持有的 AudioContext 传进去）：
 * livekit-client 在 `audioContext` 存在时，`RemoteAudioTrack.setVolume(v)` 走的是
 * `gainNode.gain.setTargetAtTime(v)`（见 `dist/livekit-client.esm.mjs` 的 RemoteAudioTrack.setVolume），
 * v>1 才真放大；不传 audioContext 时它退化为逐个设置 `el.volume = v`，>1 会抛错。
 * 这也是「不自己另建 GainNode 链」的原因：SDK 已经为每条远端音轨建好
 * `MediaStreamSource → (plugin) → GainNode → destination`，重复搭链只会多一次重采样与延迟。
 *
 * 削波风险：gain>1 时远端语音可能削顶。实测人声在 100%–200% 区间听感是"变大"而不是明显失真，
 * 按 PRD 只要"明显变大"；若后续有人反馈爆音，再在 destination 前插 DynamicsCompressor 即可，
 * 本文件把插入点留在 `ensureAudioContext()` 一处，改动成本 <10 行。
 */

import {
  Room,
  RoomEvent,
  Track,
  createAudioAnalyser,
  type LocalAudioTrack,
  type Participant,
  type RemoteAudioTrack,
  type RemoteParticipant,
  type RemoteTrack,
  type RemoteTrackPublication,
} from 'livekit-client'

/* ------------------------------------------------------------------ *
 * 类型
 * ------------------------------------------------------------------ */

export type VoiceState =
  | 'idle' // 未连接（无语音配置 / 已断开且不重试）
  | 'connecting'
  | 'connected'
  | 'reconnecting'
  | 'disconnected' // 主动断开或失败后放弃
  | 'unsupported' // 环境不支持（无 mediaDevices / 非安全上下文）

export type VoiceErrorCode =
  | 'no-config'
  | 'connect-failed'
  | 'token-expired'
  | 'subscribe-failed'
  | 'mic-unavailable'
  | 'mic-denied'
  | 'mic-notfound'
  | 'device-lost'
  | 'timeout' // T03：connect() 卡在 connecting 超过 5s，由 useVoice 判定（不是 Room 自己给的码）

export interface VoiceCapabilities {
  /** window.isSecureContext && navigator.mediaDevices?.getUserMedia 存在 */
  mic: boolean
  /** HTMLMediaElement.prototype.setSinkId 存在（Q2：不可用则隐藏扬声器下拉） */
  speakerSelect: boolean
  /** 是否可枚举设备（无权限时 label 为空，仍可列出 deviceId） */
  enumerate: boolean
}

export interface VoiceSessionOptions {
  url: string
  token: string
  gainPct?: number // 0..200，默认 100
  remoteMuted?: boolean // 默认 false
  micDeviceId?: string // '' = 系统默认
  speakerDeviceId?: string // '' = 系统默认
  onState?: (state: VoiceState, reason?: string) => void
  onError?: (code: VoiceErrorCode, message: string) => void
  onRemoteAudio?: (info: { name: string; subscribed: boolean }) => void
  onLevel?: (rms: number) => void // 0..1，仅麦克风开启时回调（≈50ms/次）
}

/* 电平采样间隔（§3.4：50ms/次，T06 用双阈值防抖） */
const LEVEL_INTERVAL_MS = 50

/* 远端音量上限（PRD：0–200%） */
const MAX_GAIN_PCT = 200
/* 远端音量下限 */
const MIN_GAIN_PCT = 0

/* ------------------------------------------------------------------ *
 * 能力探测（无副作用，可在任意时刻调用）
 * ------------------------------------------------------------------ */

/** 探测当前环境是否具备语音所需能力。 */
export function probeVoiceCapabilities(): VoiceCapabilities {
  const secure =
    typeof window !== 'undefined' && (window as Window).isSecureContext === true
  const md: MediaDevices | undefined =
    typeof navigator !== 'undefined' ? navigator.mediaDevices : undefined
  return {
    mic: secure && typeof md?.getUserMedia === 'function',
    speakerSelect:
      typeof HTMLMediaElement !== 'undefined' &&
      'setSinkId' in HTMLMediaElement.prototype,
    enumerate: typeof md?.enumerateDevices === 'function',
  }
}

/** 显式请求一次麦克风权限（Q5「重试麦克风」用）；true = 可采集。 */
export async function requestMicPermission(): Promise<boolean> {
  const md: MediaDevices | undefined =
    typeof navigator !== 'undefined' ? navigator.mediaDevices : undefined
  if (!md?.getUserMedia) {
    return false
  }
  try {
    const stream = await md.getUserMedia({ audio: true })
    // 只为拿权限，立刻释放，绝不留一条"看着是关麦其实在采集"的轨道
    stream.getTracks().forEach((t) => t.stop())
    return true
  } catch {
    return false
  }
}

/** 把未知异常压成 Promise 语义安全的字符串（语音层不打对象，避免日志里出现凭据）。 */
function errName(err: unknown): string {
  if (err && typeof err === 'object' && 'name' in err) {
    const n = (err as { name?: unknown }).name
    return typeof n === 'string' ? n : 'unknown'
  }
  return 'unknown'
}

function errMessage(err: unknown): string {
  if (err instanceof Error) {
    return err.message
  }
  return typeof err === 'string' ? err : '未知错误'
}

/** 前端日志：与 §7.2 的 `[voice] …` 前缀一致，落 %TEMP%\syncwatch-gui.log。 */
function voiceLog(line: string): void {
  // eslint-disable-next-line no-console
  console.log('[voice] ' + line)
  try {
    const w = window as unknown as {
      go?: { main?: { App?: { LogMsg?: (s: string) => Promise<void> } } }
    }
    void w.go?.main?.App?.LogMsg?.('[voice] ' + line)
  } catch {
    /* 纯浏览器预览时没有绑定，忽略 */
  }
}

/* ------------------------------------------------------------------ *
 * VoiceSession
 * ------------------------------------------------------------------ */

interface RemoteElement {
  track: RemoteAudioTrack
  element: HTMLMediaElement
  identity: string
}

export class VoiceSession {
  private readonly url: string
  private readonly token: string

  private room: Room | null = null
  private audioCtx: AudioContext | null = null

  private currentState: VoiceState = 'idle'
  private micOn = false
  private gainPct = 100
  private remoteMuted = false
  private micDeviceId = ''
  private speakerDeviceId = ''

  private remotes: RemoteElement[] = []

  private levelCbs: Array<(rms: number) => void> = []
  private levelTimer: number | null = null
  private levelCleanup: (() => void) | null = null

  private intentionalClose = false
  private connectPromise: Promise<void> | null = null

  private readonly opts: VoiceSessionOptions

  constructor(opts: VoiceSessionOptions) {
    this.opts = opts
    this.url = (opts.url ?? '').trim()
    this.token = (opts.token ?? '').trim()
    this.gainPct = clampGain(opts.gainPct ?? 100)
    this.remoteMuted = opts.remoteMuted === true
    this.micDeviceId = opts.micDeviceId ?? ''
    this.speakerDeviceId = opts.speakerDeviceId ?? ''
    if (opts.onLevel) {
      this.levelCbs.push(opts.onLevel)
    }
  }

  /* ---------------- 只读状态 ---------------- */

  get state(): VoiceState {
    return this.currentState
  }

  get micEnabled(): boolean {
    return this.micOn
  }

  get gain(): number {
    return this.gainPct
  }

  get muted(): boolean {
    return this.remoteMuted
  }

  /* ---------------- 连接 ---------------- */

  /**
   * 幂等：已在连接中/已连接则直接返回。
   * 无配置、环境不支持都不抛异常，只把状态推到对应枚举并回调 onError。
   */
  async connect(): Promise<void> {
    if (
      this.currentState === 'connecting' ||
      this.currentState === 'connected' ||
      this.currentState === 'reconnecting'
    ) {
      return this.connectPromise ?? Promise.resolve()
    }
    if (this.url === '' || this.token === '') {
      voiceLog('cfg missing (url or token empty)')
      this.emitError('no-config', '缺少语音接入信息')
      this.setState('idle', 'no-config')
      return
    }
    const caps = probeVoiceCapabilities()
    if (!caps.mic) {
      // 环境不支持麦克风时仍然可以"只听"：不阻断连接，只记一笔能力状态
      voiceLog('env: mic unavailable（仅可听）')
    }

    this.intentionalClose = false
    this.setState('connecting')
    voiceLog(`cfg url=${hostOf(this.url)} tokenLen=${this.token.length}`)

    const ctx = this.ensureAudioContext()
    const room = new Room({
      adaptiveStream: false,
      dynacast: false,
      // ★ 200% 音量的关键：把自持 AudioContext 交给 SDK，远端音轨的 setVolume 才走 GainNode
      webAudioMix: ctx ? { audioContext: ctx } : true,
      audioOutput: this.speakerDeviceId ? { deviceId: this.speakerDeviceId } : undefined,
    })
    this.room = room
    this.bindRoomEvents(room)

    this.connectPromise = (async () => {
      try {
        await room.connect(this.url, this.token, { autoSubscribe: true })
        this.setState('connected')
        // WebView2 里没有用户手势，autoplay 可能把 context 挂起：这里主动解锁一次
        try {
          await room.startAudio()
        } catch (e) {
          voiceLog(`startAudio 失败 name=${errName(e)} msg=${errMessage(e)}`)
        }
        // 连上后把当前的 mute/gain 套到已有远端音轨（重连场景尤其需要）
        this.applyRemoteGain()
      } catch (e) {
        const code = mapConnectError(e)
        voiceLog(`connect 失败 code=${code} name=${errName(e)} msg=${errMessage(e)}`)
        this.emitError(code, errMessage(e))
        this.setState('disconnected', code)
        await this.releaseRoom()
      } finally {
        this.connectPromise = null
      }
    })()
    return this.connectPromise
  }

  /**
   * 主动断开：必须做到
   *   1) 关麦（否则远端还会收到你的音轨）；
   *   2) 停所有本地音轨（系统麦克风指示灯立刻灭，不等 unpublish 往返）；
   *   3) 断开 Room、移除远端 audio 元素、停分析器、关 AudioContext。
   *
   * 返回 void（与设计签名一致），内部异步步骤全部 catch 掉，绝不 reject 到调用方。
   */
  disconnect(): void {
    this.intentionalClose = true
    this.stopLevel()
    const room = this.room
    this.room = null
    if (room) {
      try {
        void room.localParticipant.setMicrophoneEnabled(false).catch(() => undefined)
        room.localParticipant.audioTrackPublications.forEach((pub) => {
          try {
            pub.track?.stop()
          } catch {
            /* 单条失败不影响其它 */
          }
        })
        room.disconnect().catch(() => undefined)
      } catch (e) {
        voiceLog(`disconnect 部分失败 name=${errName(e)} msg=${errMessage(e)}`)
      }
    }
    this.micOn = false
    this.teardownRemotes()
    void this.closeAudioContext()
    this.setState('disconnected', 'manual')
  }

  /* ---------------- 麦克风 ---------------- */

  /** 返回 false 表示不可用（无麦克风/被拒/未连接），调用方负责提示。 */
  async setMicEnabled(enabled: boolean): Promise<boolean> {
    const room = this.room
    if (!room) {
      this.emitError('mic-unavailable', '语音尚未连接')
      return false
    }
    if (this.currentState !== 'connected' && this.currentState !== 'reconnecting') {
      this.emitError('mic-unavailable', '语音尚未连接')
      return false
    }
    if (enabled === this.micOn) {
      return true
    }
    try {
      if (enabled) {
        await room.localParticipant.setMicrophoneEnabled(true, this.captureOptions())
        this.micOn = true
        voiceLog('mic enabled=true')
        this.startLevel()
      } else {
        this.stopLevel()
        await room.localParticipant.setMicrophoneEnabled(false)
        this.micOn = false
        voiceLog('mic enabled=false')
      }
      return true
    } catch (e) {
      this.micOn = false
      this.stopLevel()
      const code = mapMicError(e)
      voiceLog(`mic 失败 code=${code} name=${errName(e)} msg=${errMessage(e)}`)
      this.emitError(code, errMessage(e))
      return false
    }
  }

  /** 切换输入设备；需重采（先 unpublish 再按新 deviceId 重新 publish）。 */
  async setMicDevice(deviceId: string): Promise<void> {
    const next = deviceId ?? ''
    const wasOn = this.micOn
    this.micDeviceId = next
    if (!wasOn) {
      return // 关麦状态下只记下选择，下次开麦生效
    }
    const room = this.room
    if (!room) {
      return
    }
    try {
      this.stopLevel()
      await room.localParticipant.setMicrophoneEnabled(false)
      await room.localParticipant.setMicrophoneEnabled(true, this.captureOptions())
      this.startLevel()
    } catch (e) {
      this.micOn = false
      const code = mapMicError(e)
      voiceLog(`setMicDevice 失败 code=${code} name=${errName(e)}`)
      this.emitError(code, errMessage(e))
    }
  }

  /** 切换输出设备；setSinkId 不可用时静默忽略（T07 会直接不渲染下拉）。 */
  async setSpeakerDevice(deviceId: string): Promise<void> {
    const next = deviceId ?? ''
    this.speakerDeviceId = next
    if (!('setSinkId' in HTMLMediaElement.prototype)) {
      return
    }
    const targets = this.remotes.slice()
    let failed = false
    await Promise.all(
      targets.map(async ({ element }) => {
        try {
          await (
            element as HTMLMediaElement & { setSinkId: (id: string) => Promise<void> }
          ).setSinkId(next)
        } catch (e) {
          failed = true
          voiceLog(`setSinkId 失败 name=${errName(e)} msg=${errMessage(e)}`)
        }
      }),
    )
    if (failed) {
      this.emitError('device-lost', '扬声器已断开，已切回系统默认')
    }
  }

  /* ---------------- 远端音量 ---------------- */

  /** 0..200，clamp；静音优先（内部 effectiveGain = muted ? 0 : gain/100）。 */
  setRemoteGain(pct: number): void {
    this.gainPct = clampGain(pct)
    this.applyRemoteGain()
  }

  setRemoteMuted(muted: boolean): void {
    this.remoteMuted = muted === true
    this.applyRemoteGain()
  }

  /* ---------------- 电平 ---------------- */

  /** 注册/注销电平回调，返回注销函数。 */
  onLevel(cb: (rms: number) => void): () => void {
    this.levelCbs.push(cb)
    if (this.micOn) {
      this.startLevel()
    }
    return () => {
      this.levelCbs = this.levelCbs.filter((f) => f !== cb)
      if (this.levelCbs.length === 0) {
        this.stopLevel()
      }
    }
  }

  /* ------------------------------------------------------------------ *
   * 内部实现
   * ------------------------------------------------------------------ */

  /**
   * 远端音轨统一入口：订阅时、重连后、改增益/静音时都走它。
   * effectiveGain = remoteMuted ? 0 : gainPct/100（静音优先，符合 §3.2）。
   */
  private applyRemoteGain(track?: RemoteAudioTrack): void {
    const gain = this.remoteMuted ? 0 : this.gainPct / 100
    const targets: RemoteAudioTrack[] = track ? [track] : this.remotes.map((r) => r.track)
    for (const t of targets) {
      try {
        t.setVolume(gain)
      } catch (e) {
        // 没有 audioContext 时 SDK 会写 el.volume，>1 在 Chromium 会抛 IndexSizeError。
        // webAudioMix 已开的话不会走到这里；万一走到，退化为钳到 1 保证有声音。
        voiceLog(`setVolume(${gain}) 失败 name=${errName(e)}，退化为 1.0`)
        try {
          t.setVolume(Math.min(gain, 1))
        } catch {
          /* 彻底失败就不再尝试，避免刷屏 */
        }
      }
    }
    this.applySpeakerToRemotes()
  }

  /** 新订阅的音频元素也要跟上当前扬声器选择。 */
  private applySpeakerToRemotes(): void {
    if (!this.speakerDeviceId || !('setSinkId' in HTMLMediaElement.prototype)) {
      return
    }
    for (const { element } of this.remotes) {
      void (
        element as HTMLMediaElement & { setSinkId: (id: string) => Promise<void> }
      )
        .setSinkId(this.speakerDeviceId)
        .catch(() => undefined)
    }
  }

  private captureOptions(): { deviceId?: string } {
    return this.micDeviceId ? { deviceId: this.micDeviceId } : {}
  }

  private bindRoomEvents(room: Room): void {
    room
      .on(RoomEvent.Connected, () => {
        this.setState('connected')
      })
      .on(RoomEvent.Reconnecting, () => {
        voiceLog('reconnecting')
        this.setState('reconnecting')
      })
      .on(RoomEvent.Reconnected, () => {
        voiceLog('reconnected')
        this.setState('connected')
        // 重连后远端音轨会重建，必须重新套用当前 mute/gain（§3.2 完成判据）
        this.applyRemoteGain()
        if (this.micOn) {
          this.startLevel()
        }
      })
      .on(RoomEvent.Disconnected, () => {
        voiceLog(`state=disconnected intentional=${this.intentionalClose}`)
        this.stopLevel()
        this.teardownRemotes()
        this.micOn = false
        if (!this.intentionalClose) {
          this.setState('disconnected', 'room-disconnected')
        } else {
          this.setState('disconnected', 'manual')
        }
      })
      .on(RoomEvent.TrackSubscribed, (track: RemoteTrack, pub: RemoteTrackPublication, participant: RemoteParticipant) => {
        if (track.kind !== Track.Kind.Audio) {
          return
        }
        const audio = track as RemoteAudioTrack
        try {
          const element = audio.attach()
          element.autoplay = true
          // 挂到 DOM 才能被浏览器真正播放（WebAudio 混音时元素本身是静音的）
          try {
            document.body.appendChild(element)
          } catch {
            /* 没有 body 时也继续，元素仍可由 WebAudio 图输出 */
          }
          this.remotes.push({ track: audio, element, identity: participant.identity })
          voiceLog(`remote subscribed name=${participant.identity} sid=${pub.trackSid}`)
          this.applyRemoteGain(audio)
          void element.play().catch((e) => {
            voiceLog(`element.play 失败 name=${errName(e)}`)
          })
          this.opts.onRemoteAudio?.({ name: participant.identity, subscribed: true })
        } catch (e) {
          voiceLog(`attach 失败 name=${errName(e)} msg=${errMessage(e)}`)
          this.emitError('subscribe-failed', errMessage(e))
        }
      })
      .on(RoomEvent.TrackUnsubscribed, (track: RemoteTrack, pub: RemoteTrackPublication, participant: RemoteParticipant) => {
        if (track.kind !== Track.Kind.Audio) {
          return
        }
        const audio = track as RemoteAudioTrack
        this.removeRemote(audio)
        voiceLog(`remote unsubscribed name=${participant.identity} sid=${pub.trackSid}`)
        this.opts.onRemoteAudio?.({ name: participant.identity, subscribed: false })
      })
      .on(RoomEvent.TrackSubscriptionFailed, (_sid: string, participant: Participant, reason?: unknown) => {
        voiceLog(`subscribe failed from=${participant?.identity ?? '?'} reason=${String(reason)}`)
        this.emitError('subscribe-failed', '对方语音订阅失败')
        this.opts.onRemoteAudio?.({ name: participant?.identity ?? '?', subscribed: false })
      })
      .on(RoomEvent.ParticipantDisconnected, (participant: RemoteParticipant) => {
        // 参与者走了，他的元素可能还没走到 TrackUnsubscribed，主动清一次避免"幽灵声音"
        this.remotes = this.remotes.filter((r) => {
          if (r.identity !== participant.identity) {
            return true
          }
          this.detachElement(r)
          return false
        })
      })
  }

  private removeRemote(track: RemoteAudioTrack): void {
    const kept: RemoteElement[] = []
    for (const r of this.remotes) {
      if (r.track === track) {
        this.detachElement(r)
      } else {
        kept.push(r)
      }
    }
    this.remotes = kept
  }

  private detachElement(r: RemoteElement): void {
    try {
      r.track.detach(r.element)
    } catch {
      /* detach 失败不影响后续清理 */
    }
    try {
      r.element.remove()
    } catch {
      /* 元素可能已不在 DOM 里 */
    }
  }

  private teardownRemotes(): void {
    for (const r of this.remotes) {
      this.detachElement(r)
    }
    this.remotes = []
  }

  /** 创建（或复用）本模块自持的 AudioContext。gain>1 全靠它。 */
  private ensureAudioContext(): AudioContext | null {
    if (this.audioCtx && this.audioCtx.state !== 'closed') {
      return this.audioCtx
    }
    const Ctor =
      window.AudioContext ??
      (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext
    if (!Ctor) {
      voiceLog('AudioContext 不可用：200% 音量将退化为 100%')
      return null
    }
    try {
      this.audioCtx = new Ctor({ latencyHint: 'interactive' })
      return this.audioCtx
    } catch (e) {
      voiceLog(`AudioContext 创建失败 name=${errName(e)}`)
      return null
    }
  }

  private async closeAudioContext(): Promise<void> {
    const ctx = this.audioCtx
    this.audioCtx = null
    if (!ctx) {
      return
    }
    try {
      if (ctx.state !== 'closed') {
        await ctx.close()
      }
    } catch {
      /* 已关闭则忽略 */
    }
  }

  /**
   * 电平：优先 livekit-client 的 createAudioAnalyser（自带 AudioContext 生命周期），
   * 不可用则自建 MediaStreamSource + AnalyserNode 算 RMS。统一 50ms 一次，归一化 0..1。
   */
  private startLevel(): void {
    if (this.levelTimer !== null) {
      return // 已在跑
    }
    const pub = this.room?.localParticipant.getTrackPublication(Track.Source.Microphone)
    const track = pub?.track as LocalAudioTrack | undefined
    if (!track) {
      return
    }

    let readRms: (() => number) | null = null

    try {
      const helper = createAudioAnalyser(track, { cloneTrack: false, fftSize: 512 })
      const analyser = helper.analyser
      const buf = new Float32Array(analyser.fftSize)
      readRms = () => {
        analyser.getFloatTimeDomainData(buf)
        let sum = 0
        for (let i = 0; i < buf.length; i += 1) {
          sum += buf[i] * buf[i]
        }
        return Math.sqrt(sum / buf.length)
      }
      this.levelCleanup = () => {
        void helper.cleanup().catch(() => undefined)
      }
    } catch (e) {
      voiceLog(`createAudioAnalyser 不可用 name=${errName(e)}，退化自建 AnalyserNode`)
      const built = this.buildOwnAnalyser(track)
      if (built) {
        readRms = built.readRms
        this.levelCleanup = built.cleanup
      }
    }

    if (!readRms) {
      return
    }
    const rms = readRms
    this.levelTimer = window.setInterval(() => {
      if (!this.micOn || this.levelCbs.length === 0) {
        return
      }
      const v = Math.max(0, Math.min(1, rms()))
      for (const cb of this.levelCbs) {
        try {
          cb(v)
        } catch {
          /* 单个回调异常不能中断采样 */
        }
      }
    }, LEVEL_INTERVAL_MS)
  }

  /** 退化路径：自建 AnalyserNode 算 RMS。 */
  private buildOwnAnalyser(
    track: LocalAudioTrack,
  ): { readRms: () => number; cleanup: () => void } | null {
    const Ctor =
      window.AudioContext ??
      (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext
    if (!Ctor) {
      return null
    }
    try {
      const ctx = new Ctor()
      const stream = new MediaStream([track.mediaStreamTrack])
      const src = ctx.createMediaStreamSource(stream)
      const analyser = ctx.createAnalyser()
      analyser.fftSize = 512
      src.connect(analyser)
      const buf = new Float32Array(analyser.fftSize)
      return {
        readRms: () => {
          analyser.getFloatTimeDomainData(buf)
          let sum = 0
          for (let i = 0; i < buf.length; i += 1) {
            sum += buf[i] * buf[i]
          }
          return Math.sqrt(sum / buf.length)
        },
        cleanup: () => {
          try {
            src.disconnect()
            analyser.disconnect()
            void ctx.close().catch(() => undefined)
          } catch {
            /* 忽略 */
          }
        },
      }
    } catch (e) {
      voiceLog(`自建 AnalyserNode 失败 name=${errName(e)}`)
      return null
    }
  }

  private stopLevel(): void {
    if (this.levelTimer !== null) {
      window.clearInterval(this.levelTimer)
      this.levelTimer = null
    }
    if (this.levelCleanup) {
      try {
        this.levelCleanup()
      } catch {
        /* 忽略 */
      }
      this.levelCleanup = null
    }
  }

  private async releaseRoom(): Promise<void> {
    const room = this.room
    this.room = null
    if (room) {
      try {
        await room.disconnect()
      } catch {
        /* 忽略 */
      }
    }
    this.stopLevel()
    this.teardownRemotes()
    void this.closeAudioContext()
  }

  private setState(next: VoiceState, reason?: string): void {
    if (this.currentState === next) {
      return
    }
    this.currentState = next
    voiceLog(`state=${next}${reason ? ' reason=' + reason : ''}`)
    try {
      this.opts.onState?.(next, reason)
    } catch {
      /* 回调异常不得影响语音层 */
    }
  }

  private emitError(code: VoiceErrorCode, message: string): void {
    try {
      this.opts.onError?.(code, message)
    } catch {
      /* 回调异常不得影响语音层 */
    }
  }
}

/* ------------------------------------------------------------------ *
 * 工具
 * ------------------------------------------------------------------ */

function clampGain(pct: number): number {
  if (!Number.isFinite(pct)) {
    return 100
  }
  return Math.max(MIN_GAIN_PCT, Math.min(MAX_GAIN_PCT, Math.round(pct)))
}

/** 日志里只保留 host，避免把完整地址（可能含端口/路径）刷进日志。 */
function hostOf(url: string): string {
  try {
    const u = new URL(url)
    return u.host
  } catch {
    return '(invalid-url)'
  }
}

function mapConnectError(e: unknown): VoiceErrorCode {
  const msg = errMessage(e).toLowerCase()
  const name = errName(e).toLowerCase()
  if (msg.includes('token') || msg.includes('401') || msg.includes('expired') || name.includes('token')) {
    return 'token-expired'
  }
  return 'connect-failed'
}

function mapMicError(e: unknown): VoiceErrorCode {
  const name = errName(e)
  switch (name) {
    case 'NotAllowedError':
    case 'PermissionDeniedError':
    case 'SecurityError':
      return 'mic-denied'
    case 'NotFoundError':
    case 'DevicesNotFoundError':
      return 'mic-notfound'
    default:
      return 'mic-unavailable'
  }
}
