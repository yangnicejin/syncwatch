/**
 * T00 技术验证 spike —— **仅本机验证用，不参与正式 UI**。
 *
 * 打开方式（两者等价，任选其一）：
 *   1. 带查询参数：`?spike=1`；
 *   2. 构建期打标：`VITE_SPIKE=1 npx vite build`（Wails 窗口拿不到查询参数时使用）。
 *
 * 约束（很重要）：
 *   - 源码内**不写**任何真实服务器地址 / 令牌；同步信令地址运行期按以下顺序取：
 *     `localStorage['spike.syncServer']` → 构建期 `VITE_SPIKE_SERVER` → 页面输入框。
 *   - 房间码同理：`localStorage['spike.room']` → 构建期 `VITE_SPIKE_ROOM` → 输入框（默认 SPIKE01）。
 *   - 全部结论同时写 DOM 与 `%TEMP%\syncwatch-gui.log`（经 Wails 绑定 LogMsg），
 *     这样在无控制台的 GUI 里也能把结论取出。
 */

import { useCallback, useEffect, useRef, useState } from 'react'
import { Room, RoomEvent, Track } from 'livekit-client'
import type { RemoteAudioTrack } from 'livekit-client'
import { VoiceSession } from './voice'

/** Wails 绑定在纯浏览器里不存在，这里统一兜底成 console。 */
async function logLine(line: string): Promise<void> {
  // eslint-disable-next-line no-console
  console.log('[spike] ' + line)
  try {
    const w = window as unknown as { go?: { main?: { App?: { LogMsg?: (s: string) => Promise<void> } } } }
    const fn = w.go?.main?.App?.LogMsg
    if (fn) {
      await fn('[spike] ' + line)
      return
    }
  } catch {
    /* 忽略：浏览器里没有绑定 */
  }
}

function envString(key: string): string {
  const env = import.meta.env as Record<string, unknown>
  const v = env[key]
  return typeof v === 'string' ? v : ''
}

function lsGet(key: string): string {
  try {
    return localStorage.getItem(key) ?? ''
  } catch {
    return ''
  }
}

function errorName(err: unknown): string {
  if (err && typeof err === 'object' && 'name' in err) {
    return String((err as { name?: unknown }).name ?? 'unknown')
  }
  return 'unknown'
}

function errorMessage(err: unknown): string {
  if (err instanceof Error) return err.message
  return String(err)
}

/** 从同步信令的 hello 里取语音配置。 */
interface HelloMsg {
  type?: string
  room?: string
  voiceUrl?: string
  voiceToken?: string
  error?: string
}

function joinSyncAndReadHello(
  wsUrl: string,
  roomCode: string,
  name: string,
): Promise<HelloMsg> {
  return new Promise<HelloMsg>((resolve, reject) => {
    let settled = false
    const ws = new WebSocket(wsUrl)
    const timer = window.setTimeout(() => {
      if (!settled) {
        settled = true
        try {
          ws.close()
        } catch {
          /* ignore */
        }
        reject(new Error('hello 超时（8s）'))
      }
    }, 8000)
    const finish = (fn: () => void) => {
      if (settled) return
      settled = true
      window.clearTimeout(timer)
      try {
        ws.close()
      } catch {
        /* ignore */
      }
      fn()
    }
    ws.onopen = () => {
      ws.send(JSON.stringify({ type: 'join', name, room: roomCode }))
    }
    ws.onmessage = (ev: MessageEvent<string>) => {
      let m: HelloMsg
      try {
        m = JSON.parse(ev.data) as HelloMsg
      } catch {
        return
      }
      if (m.type === 'hello') {
        finish(() => resolve(m))
      } else if (m.type === 'joinError' || m.type === 'error') {
        finish(() => reject(new Error(m.error ?? 'join 被拒绝')))
      }
    }
    ws.onerror = () => {
      finish(() => reject(new Error('WebSocket 连接失败')))
    }
    ws.onclose = () => {
      finish(() => reject(new Error('WebSocket 未拿到 hello 就关闭')))
    }
  })
}

/** 用分析器测一段振荡器的 RMS，用来验证 GainNode > 1 是否真的放大。 */
async function measureGainScaling(): Promise<void> {
  const Ctx =
    window.AudioContext ??
    (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext
  if (!Ctx) {
    await logLine('gain-test: AudioContext 不可用')
    return
  }
  const ctx = new Ctx({ latencyHint: 'interactive' })
  await logLine(`gain-test: ctx.state(before resume)=${ctx.state}`)
  if (ctx.state === 'suspended') {
    try {
      await ctx.resume()
      await logLine(`gain-test: ctx.state(after resume)=${ctx.state}`)
    } catch (e) {
      await logLine(`gain-test: resume 失败 name=${errorName(e)} msg=${errorMessage(e)}`)
    }
  }
  const osc = ctx.createOscillator()
  osc.type = 'sine'
  osc.frequency.value = 440
  const gain = ctx.createGain()
  gain.gain.value = 1
  const analyser = ctx.createAnalyser()
  analyser.fftSize = 1024
  osc.connect(gain)
  gain.connect(analyser)
  analyser.connect(ctx.destination)
  osc.start()

  const buf = new Float32Array(analyser.fftSize)
  const rms = (): number => {
    analyser.getFloatTimeDomainData(buf)
    let sum = 0
    for (let i = 0; i < buf.length; i += 1) sum += buf[i] * buf[i]
    return Math.sqrt(sum / buf.length)
  }
  const wait = (ms: number) => new Promise<void>((r) => window.setTimeout(r, ms))

  await wait(250)
  gain.gain.value = 1
  await wait(120)
  const rms1 = rms()
  gain.gain.value = 2
  await wait(120)
  const rms2 = rms()
  osc.stop()
  osc.disconnect()
  gain.disconnect()
  analyser.disconnect()
  await ctx.close()
  const ratio = rms1 > 0 ? rms2 / rms1 : 0
  const verdict = rms1 > 0 ? (ratio > 1.7 && ratio < 2.3 ? 'PASS' : 'UNEXPECTED') : 'INCONCLUSIVE(silent)'
  await logLine(
    `gain-test: GainNode rms@1.0=${rms1.toFixed(4)} rms@2.0=${rms2.toFixed(4)} ratio=${ratio.toFixed(2)} ${verdict}`,
  )
}

/** HTMLMediaElement.volume 的钳制行为（决定「200%」能否走 element 音量）。 */
async function measureElementVolumeClamp(): Promise<void> {
  const el = new Audio()
  try {
    el.volume = 2
    await logLine(`element-volume: new Audio().volume=2 → read back ${el.volume}`)
  } catch (e) {
    // Chromium 实测：设置 >1 是 TypeError（不是静默钳制），所以 200% 必须走 WebAudio
    await logLine(`element-volume: .=2 → 抛错 name=${errorName(e)} msg=${errorMessage(e)}`)
  }
  const el2 = new Audio()
  try {
    el2.volume = -1
    await logLine(`element-volume: .= -1 → read back ${el2.volume}`)
  } catch (e) {
    await logLine(`element-volume: .= -1 → 抛错 name=${errorName(e)}`)
  }
}

/**
 * T00 第 1/2 项的自动探针：进页面就跑，不需要任何点击，结论压成**一行**固定格式，
 * 由 LogMsg 落到 %TEMP%\syncwatch-gui.log，构建后直接读日志即可。
 *
 * [spike] secure=<bool> mediaDevices=<bool> gum=<ok|NotAllowedError|NotFoundError|timeout|other:xxx> inputs=<n>
 */
async function runT00Probe(): Promise<void> {
  const secure = window.isSecureContext === true
  const md: MediaDevices | undefined =
    typeof navigator !== 'undefined' ? navigator.mediaDevices : undefined
  const hasMd = typeof md === 'object' && md !== null
  const hasGum = typeof md?.getUserMedia === 'function'

  let gum = 'other:no-getUserMedia'
  if (hasGum && md) {
    // 3 秒超时：WebView2 里权限被挂住（不弹也不拒）时不能干等
    const attempt = (async () => {
      const stream = await md.getUserMedia({ audio: true })
      // 只为取证，立刻释放；不留下一条"看着没在用其实在采集"的轨道
      const tracks = stream.getAudioTracks()
      const label = tracks[0]?.label ?? ''
      const state = tracks[0]?.readyState ?? ''
      stream.getTracks().forEach((t) => t.stop())
      return { label, state, count: tracks.length }
    })()
    const timeout = new Promise<never>((_, reject) => {
      window.setTimeout(() => reject(new Error('timeout')), 3000)
    })
    try {
      const info = await Promise.race([attempt, timeout])
      gum = 'ok'
      await logLine(`mic detail: tracks=${info.count} label=${info.label} readyState=${info.state}`)
    } catch (e) {
      const name = errorName(e)
      if (name === 'NotAllowedError' || name === 'NotFoundError') {
        gum = name
      } else if (errorMessage(e) === 'timeout') {
        gum = 'timeout'
      } else {
        gum = 'other:' + name
      }
    }
  }

  let inputs = -1
  if (md?.enumerateDevices) {
    try {
      const list = await md.enumerateDevices()
      inputs = list.filter((d) => d.kind === 'audioinput').length
    } catch (e) {
      await logLine(`probe: enumerateDevices 失败 name=${errorName(e)}`)
    }
  }

  // ★ 这一行是给主理人直接 grep 的固定格式，改动会破坏自动化，别动
  await logLine(`[spike] secure=${secure} mediaDevices=${hasMd} gum=${gum} inputs=${inputs}`)
}

async function runCapabilityProbe(): Promise<boolean> {
  const secure = window.isSecureContext
  const md = navigator.mediaDevices as MediaDevices | undefined
  const gum = typeof md?.getUserMedia
  await logLine(`cap: isSecureContext=${secure} mediaDevices=${typeof md} getUserMedia=${gum}`)
  await logLine(
    `cap: MediaRecorder=${typeof window.MediaRecorder} AudioContext=${typeof window.AudioContext} ` +
      `setSinkId=${'setSinkId' in HTMLMediaElement.prototype} origin=${location.origin}`,
  )
  if (md?.enumerateDevices) {
    try {
      const list = await md.enumerateDevices()
      const mic = list.filter((d) => d.kind === 'audioinput')
      const spk = list.filter((d) => d.kind === 'audiooutput')
      await logLine(`cap: enumerateDevices total=${list.length} audioinput=${mic.length} audiooutput=${spk.length}`)
      await logLine(
        `cap: mic labels=${JSON.stringify(mic.map((d) => d.label || '(empty)'))}`,
      )
    } catch (e) {
      await logLine(`cap: enumerateDevices 失败 name=${errorName(e)} msg=${errorMessage(e)}`)
    }
  }
  return secure && gum === 'function'
}

/** 采集麦克风；成功返回 MediaStream，失败记录错误并返回 null。 */
async function probeMic(): Promise<MediaStream | null> {
  try {
    const stream = await navigator.mediaDevices.getUserMedia({ audio: true })
    const track = stream.getAudioTracks()[0]
    await logLine(
      `mic: getUserMedia OK tracks=${stream.getAudioTracks().length} ` +
        `label=${track?.label ?? '(none)'} readyState=${track?.readyState ?? '(none)'}` +
        ` settings=${JSON.stringify(track?.getSettings?.() ?? {})}`,
    )
    return stream
  } catch (e) {
    await logLine(`mic: getUserMedia FAIL name=${errorName(e)} msg=${errorMessage(e)}`)
    return null
  }
}

interface SpikeResult {
  syncUrl: string
  room: string
}

/** 用真实 LiveKit 跑一遍 voice.ts 的 VoiceSession（发布 / 电平 / 增益 / 静音 / 断开）。 */
async function verifyVoiceSession(syncUrl: string, roomCode: string): Promise<void> {
  await logLine('--- voice.ts VoiceSession 验证开始 ---')
  let hello: HelloMsg
  try {
    hello = await joinSyncAndReadHello(syncUrl, roomCode, 'spike-vs')
  } catch (e) {
    await logLine(`vs: 取 token 失败 name=${errorName(e)} msg=${errorMessage(e)}`)
    return
  }
  if (!hello.voiceUrl || !hello.voiceToken) {
    await logLine('vs: 服务端无语音配置，跳过')
    return
  }

  const levels: number[] = []
  const states: string[] = []
  const errors: string[] = []
  const vs = new VoiceSession({
    url: hello.voiceUrl,
    token: hello.voiceToken,
    gainPct: 200,
    onState: (s, r) => {
      states.push(`${s}${r ? '/' + r : ''}`)
      void logLine(`vs state=${s}${r ? ' reason=' + r : ''}`)
    },
    onError: (c, m) => {
      errors.push(`${c}:${m}`)
      void logLine(`vs error code=${c} msg=${m}`)
    },
    onLevel: (rms) => {
      levels.push(rms)
    },
  })

  await vs.connect()
  const micOk = await vs.setMicEnabled(true)
  await logLine(`vs: micEnabled=${micOk} state=${vs.state}`)
  // 采 1.2s 电平，确认 analyser 真的在出数（说话/环境噪声都会 >0）
  await new Promise((r) => window.setTimeout(r, 1200))
  const maxLv = levels.length ? Math.max(...levels) : 0
  const avgLv = levels.length ? levels.reduce((a, b) => a + b, 0) / levels.length : 0
  await logLine(`vs: level samples=${levels.length} max=${maxLv.toFixed(4)} avg=${avgLv.toFixed(4)}`)

  // 增益/静音：本机没有第二个参与者，这里验证的是"调用不抛异常 + 状态可回读"
  vs.setRemoteGain(200)
  await logLine(`vs: setRemoteGain(200) → gain=${vs.gain}`)
  vs.setRemoteGain(0)
  await logLine(`vs: setRemoteGain(0) → gain=${vs.gain}`)
  vs.setRemoteGain(999)
  await logLine(`vs: setRemoteGain(999) clamp → gain=${vs.gain}`)
  vs.setRemoteMuted(true)
  await logLine(`vs: setRemoteMuted(true) → muted=${vs.muted}（调用无异常）`)
  vs.setRemoteMuted(false)

  await vs.setSpeakerDevice('')
  await vs.setMicDevice('')
  await logLine(`vs: 设备切换调用完成 state=${vs.state}`)

  vs.disconnect()
  await new Promise((r) => window.setTimeout(r, 600))
  await logLine(`vs: disconnect 后 state=${vs.state} micEnabled=${vs.micEnabled}`)
  await logLine(`vs: 状态序列=${states.join(' → ')}`)
  await logLine(`vs: 错误条数=${errors.length}${errors.length ? ' [' + errors.join(' | ') + ']' : ''}`)
  await logLine('--- voice.ts VoiceSession 验证结束 ---')
}

async function runSpike(syncUrl: string, roomCode: string): Promise<void> {
  await logLine('=========== T00 spike start ===========')
  // ★ 先跑自动探针（不需要任何点击、不需要服务器地址），结论是一行固定格式
  await runT00Probe()

  const usable = await runCapabilityProbe()
  await measureElementVolumeClamp()
  await measureGainScaling()

  if (syncUrl === '') {
    await logLine('spike: 未提供同步信令地址，跳过 LiveKit 部分（探针结论已写入）')
    await logLine('=========== T00 spike end ===========')
    return
  }

  const micStream = usable ? await probeMic() : null

  // ---- 同步信令 → hello → LiveKit ----
  let voiceUrl = ''
  let voiceToken = ''
  try {
    const hello = await joinSyncAndReadHello(syncUrl, roomCode, 'spike')
    voiceUrl = hello.voiceUrl ?? ''
    voiceToken = hello.voiceToken ?? ''
    await logLine(
      `sync: hello room=${hello.room ?? ''} voiceUrl=${voiceUrl === '' ? '(none)' : voiceUrl} ` +
        `voiceTokenLen=${voiceToken.length}`,
    )
  } catch (e) {
    await logLine(`sync: join 失败 name=${errorName(e)} msg=${errorMessage(e)}`)
    await logLine('=========== T00 spike end (sync failed) ===========')
    return
  }

  if (!voiceUrl || !voiceToken) {
    await logLine('livekit: 服务端未下发 voiceUrl/voiceToken（该服务端未配置 LIVEKIT_*）')
    await logLine('=========== T00 spike end ===========')
    return
  }

  // webAudioMix: true → 远端音轨走 WebAudio 图（GainNode），setVolume(>1) 才能真放大。
  const room = new Room({ adaptiveStream: false, dynacast: false, webAudioMix: true })
  room.on(RoomEvent.Connected, () => {
    void logLine('livekit: event Connected')
  })
  room.on(RoomEvent.Disconnected, () => {
    void logLine('livekit: event Disconnected')
  })
  room.on(RoomEvent.TrackSubscribed, (track, pub, participant) => {
    const el = track.attach()
    el.autoplay = true
    void logLine(
      `livekit: TrackSubscribed kind=${track.kind} sid=${pub.trackSid} from=${participant.identity} ` +
        `elementVolume=${el.volume} muted=${el.muted}`,
    )
    void el.play().catch((e) => logLine(`livekit: element.play 失败 ${errorMessage(e)}`))
  })
  room.on(RoomEvent.TrackSubscriptionFailed, (sid, participant, reason) => {
    void logLine(`livekit: TrackSubscriptionFailed sid=${sid} from=${participant.identity ?? '?'} reason=${String(reason)}`)
  })

  try {
    await room.connect(voiceUrl, voiceToken, { autoSubscribe: true })
    const roomWithCtx = room as unknown as { audioContext?: AudioContext }
    await logLine(
      `livekit: connect OK state=${room.state} audioContext=${roomWithCtx.audioContext?.state ?? '(none)'}`,
    )
  } catch (e) {
    await logLine(`livekit: connect FAIL name=${errorName(e)} msg=${errorMessage(e)}`)
    await logLine('=========== T00 spike end (connect failed) ===========')
    return
  }

  try {
    await room.startAudio()
    const roomWithCtx = room as unknown as { audioContext?: AudioContext }
    await logLine(`livekit: startAudio OK audioContext=${roomWithCtx.audioContext?.state ?? '(none)'}`)
  } catch (e) {
    await logLine(`livekit: startAudio FAIL name=${errorName(e)} msg=${errorMessage(e)}`)
  }

  // ---- 发布：有麦克风就发真麦克风，没有就发 440Hz 测试音（只为验证 publish 链路） ----
  let publishedKind = 'none'
  try {
    if (micStream) {
      const track = micStream.getAudioTracks()[0]
      const pub = await room.localParticipant.publishTrack(track, {
        source: Track.Source.Microphone,
        name: 'spike-mic',
      })
      publishedKind = 'microphone'
      await logLine(`publish: OK source=microphone sid=${pub.trackSid} muted=${pub.isMuted}`)
    } else {
      const Ctx = window.AudioContext
      if (Ctx) {
        const ctx = new Ctx()
        if (ctx.state === 'suspended') await ctx.resume().catch(() => undefined)
        const osc = ctx.createOscillator()
        osc.frequency.value = 440
        const g = ctx.createGain()
        g.gain.value = 0.1
        const dest = ctx.createMediaStreamDestination()
        osc.connect(g)
        g.connect(dest)
        osc.start()
        const track = dest.stream.getAudioTracks()[0]
        const pub = await room.localParticipant.publishTrack(track, {
          source: Track.Source.Microphone,
          name: 'spike-tone-440',
        })
        publishedKind = 'tone-440'
        await logLine(`publish: OK source=tone-440 sid=${pub.trackSid} ctx=${ctx.state}`)
      } else {
        await logLine('publish: SKIP（无麦克风且无 AudioContext）')
      }
    }
  } catch (e) {
    await logLine(`publish: FAIL name=${errorName(e)} msg=${errorMessage(e)}`)
  }

  // ---- 远端成员（单机时为空；有第二台设备/第二个客户端时才非空） ----
  const remotes = Array.from(room.remoteParticipants.values())
  await logLine(`livekit: remoteParticipants=${remotes.length} [${remotes.map((p) => p.identity).join(',')}]`)
  for (const p of remotes) {
    for (const pub of p.audioTrackPublications.values()) {
      const t = pub.track as unknown as RemoteAudioTrack
      if (!t) continue
      t.setVolume(2)
      const applied = (t as unknown as { elementVolume?: number }).elementVolume
      await logLine(
        `livekit: remote setVolume(2.0) → elementVolume=${String(applied)} ` +
          `audioContext=${(t as unknown as { audioContext?: AudioContext }).audioContext ? 'yes' : 'no'}`,
      )
    }
  }

  await logLine(`spike: published=${publishedKind}`)

  // 收尾：释放麦克风，保证系统麦克风指示灯熄灭
  try {
    micStream?.getTracks().forEach((t) => t.stop())
    await room.localParticipant.setMicrophoneEnabled(false).catch(() => undefined)
    await room.disconnect()
    await logLine('livekit: disconnect OK')
  } catch (e) {
    await logLine(`livekit: disconnect FAIL ${errorMessage(e)}`)
  }
  await logLine('=========== T00 spike end ===========')

  // T02：再用正式模块跑一遍（同一个身份，上一条连接已经断开，不冲突）
  await verifyVoiceSession(syncUrl, roomCode)
}

export default function Spike() {
  const [lines, setLines] = useState<string[]>([])
  const [syncUrl, setSyncUrl] = useState<string>(
    () => lsGet('spike.syncServer') || envString('VITE_SPIKE_SERVER'),
  )
  const [room, setRoom] = useState<string>(() => lsGet('spike.room') || envString('VITE_SPIKE_ROOM') || 'SPIKE01')
  const started = useRef(false)
  const localLog = useCallback((line: string) => {
    setLines((prev) => [...prev, line])
  }, [])

  // 把 logLine 的同一份内容镜像到 DOM（logLine 里的 console 不便于人看）
  useEffect(() => {
    const orig = console.log
    console.log = (...args: unknown[]) => {
      if (typeof args[0] === 'string' && args[0].startsWith('[spike] ')) {
        localLog((args[0] as string).slice(8))
      }
      orig(...args)
    }
    return () => {
      console.log = orig
    }
  }, [localLog])

  const run = useCallback(
    (url: string, code: string) => {
      void (async () => {
        const api = { syncUrl: url, room: code } as SpikeResult
        try {
          localStorage.setItem('spike.syncServer', api.syncUrl)
          localStorage.setItem('spike.room', api.room)
        } catch {
          /* localStorage 不可用则忽略 */
        }
        try {
          await runSpike(api.syncUrl, api.room)
        } catch (e) {
          await logLine(`spike: 未捕获异常 ${errorMessage(e)}`)
        }
      })()
    },
    [],
  )

  // 自动跑一次：探针不需要输入；地址已在 localStorage / 构建期注入时再顺带跑 LiveKit 部分
  useEffect(() => {
    if (started.current) return
    started.current = true
    run(syncUrl.trim(), room.trim())
  }, [run, syncUrl, room])

  return (
    <div style={{ font: '13px/1.5 ui-monospace, Consolas, monospace', padding: 16, color: '#eee', background: '#14161a' }}>
      <h3 style={{ margin: '0 0 4px', font: '600 15px system-ui' }}>T00 spike（仅本机验证用，不参与正式 UI）</h3>
      <p style={{ margin: '0 0 12px', color: '#8a8f98' }}>
        结论同时写入 %TEMP%\syncwatch-gui.log，前缀 <code>[spike]</code>。
      </p>
      <div style={{ display: 'flex', gap: 8, marginBottom: 8, flexWrap: 'wrap' }}>
        <input
          value={syncUrl}
          onChange={(e) => setSyncUrl(e.target.value)}
          placeholder="ws://host:8995/ws"
          style={{ flex: '1 1 320px', padding: 6, font: 'inherit', background: '#1d2026', color: '#eee', border: '1px solid #2c3038' }}
        />
        <input
          value={room}
          onChange={(e) => setRoom(e.target.value)}
          placeholder="ROOM"
          style={{ width: 120, padding: 6, font: 'inherit', background: '#1d2026', color: '#eee', border: '1px solid #2c3038' }}
        />
        <button onClick={() => run(syncUrl.trim(), room.trim())} style={{ padding: '6px 14px', font: 'inherit' }}>
          重跑
        </button>
      </div>
      <pre style={{ margin: 0, whiteSpace: 'pre-wrap', wordBreak: 'break-all', color: '#c8cdd4' }}>
        {lines.join('\n')}
      </pre>
    </div>
  )
}
