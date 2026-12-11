/**
 * useDucking —— 说话时压低影片音量（T06 / P0-B6 / US-8）。
 *
 * ## 三态分离（这是 US-8 AC4「不会恢复错音量」的根）
 *
 *   volumeBase   : 用户"意图值"（0..100）。只在【用户主动改】或【进房初始化】时变。
 *   volumeApplied: 最近一次真正下发给 mpv 的值（下沉时 = round(base*0.3)）。
 *   ducking      : 当前是否处于压低态。
 *
 * 下沉只动 `applied`，用户改音量只动 `base` —— 两者物理分离，所以"下沉期间手调滑杆"
 * 之后松口会恢复到**新 base**，而不是回到下沉前的旧值（AC4）。
 *
 * ## 阈值（真机需重调）
 *
 * T00 在本机实测：真人环境噪声下麦克风 RMS 峰值约 0.023 / 均值 0.011，
 * 因此这里先用 RMS_ON=0.020、RMS_OFF=0.012 起步。**进真机/真麦后必须按实际说话峰值再调**：
 * 说话时峰值应稳定高于 RMS_ON（建议 3–5 倍），环境噪声应低于 RMS_OFF；
 * 只改下面两个常量即可，不需要动状态机。
 *
 * 防抖：`> RMS_ON` 连续 3 帧（≈150ms）判"开口"；`< RMS_OFF` 持续 1000ms 判"安静"。
 * 两阈值之间保持现状（滞回），避免电平在阈值附近抖动导致音量来回跳。
 */

import { useCallback, useEffect, useRef, useState } from 'react'
import { LogMsg } from '../wailsjs/go/main/App'

/** 开口阈值（RMS，0..1） */
export const RMS_ON = 0.020
/** 安静阈值（RMS，0..1） */
export const RMS_OFF = 0.012
/** 连续多少帧高于 RMS_ON 判为开口（电平 50ms/帧 → 150ms） */
const FRAMES_ON = 3
/** 低于 RMS_OFF 持续多久判为安静 */
const QUIET_MS = 1000
/** 压低比例：说话时影片音量 = round(base * 0.3) */
const DUCK_RATIO = 0.3

export interface UseDuckingOptions {
  /** 用户设置里的「说话时压低影片音量」开关 */
  enabled: boolean
  /** 是否处于播放页（离房/回首页要立即恢复） */
  active: boolean
  /** 麦克风是否开启（关麦不再触发，且要立即恢复） */
  micOn: boolean
  /** 播放器是否暂停（暂停时不下发，避免留副作用） */
  paused: boolean
  /** 进播放页时的初始 base（来自 GetState().volume） */
  initialBase: number
  /** 订阅麦克风电平（voice.subscribeLevel） */
  subscribeLevel: (cb: (rms: number) => void) => () => void
  /** 真正下发音量（App 传 SetVolume 绑定） */
  apply: (v: number) => void
}

export interface UseDuckingApi {
  /** 用户意图值（UI 显示这个，不显示 applied） */
  base: number
  /** 最近一次下发的值 */
  applied: number
  /** 当前是否在压低 */
  ducking: boolean
  /** 用户改音量：只动 base；未在压低则立刻下发 */
  setBase: (v: number) => void
}

const clampVolume = (v: number): number => {
  if (!Number.isFinite(v)) return 100
  return Math.max(0, Math.min(100, Math.round(v)))
}

export function useDucking(opts: UseDuckingOptions): UseDuckingApi {
  const { enabled, active, micOn, paused, subscribeLevel, apply } = opts

  const [base, setBaseState] = useState<number>(() => clampVolume(opts.initialBase))
  const [applied, setApplied] = useState<number>(() => clampVolume(opts.initialBase))
  const [ducking, setDucking] = useState<boolean>(false)

  const baseRef = useRef<number>(clampVolume(opts.initialBase))
  const appliedRef = useRef<number>(clampVolume(opts.initialBase))
  const duckingRef = useRef<boolean>(false)
  const loudFrames = useRef<number>(0)
  const quietSince = useRef<number>(0)
  /** 最近一次运行时条件（电平回调里读，避免闭包拿到旧值） */
  const condRef = useRef({ enabled, active, micOn, paused })
  condRef.current = { enabled, active, micOn, paused }

  /** 唯一的下发出口：记 applied + 调 SetVolume */
  const send = useCallback(
    (v: number) => {
      appliedRef.current = v
      setApplied(v)
      try {
        apply(v)
      } catch {
        /* SetVolume 失败不能影响播放，下一次状态变化会再同步 */
      }
    },
    [apply],
  )

  /** 立即恢复（幂等）：只在下沉态才下发，避免"没压低也发一条"的多余 IPC */
  const duckEnd = useCallback(
    (reason: string) => {
      loudFrames.current = 0
      quietSince.current = 0
      if (!duckingRef.current) return
      duckingRef.current = false
      setDucking(false)
      send(baseRef.current)
      LogMsg(`[voice] duck end base=${baseRef.current} reason=${reason}`)
    },
    [send],
  )

  const duckStart = useCallback(() => {
    const c = condRef.current
    if (duckingRef.current) return
    if (!c.enabled || !c.active || !c.micOn) return
    if (c.paused) return
    // base==0：已经静音了，再"压到 0"没有可听变化，还会在恢复时留下错误值 —— 直接跳过
    if (baseRef.current === 0) return
    duckingRef.current = true
    setDucking(true)
    const ducked = Math.max(0, Math.round(baseRef.current * DUCK_RATIO))
    LogMsg(`[voice] duck start base=${baseRef.current}→${ducked}`)
    send(ducked)
  }, [send])

  /** 电平 → 双阈值 → 下沉/恢复 */
  const onSample = useCallback(
    (rms: number) => {
      const c = condRef.current
      if (!c.enabled || !c.active || !c.micOn || c.paused) {
        // 任何一个前置条件不成立都立即恢复，且不计帧
        duckEnd('cond-off')
        return
      }
      if (rms > RMS_ON) {
        quietSince.current = 0
        loudFrames.current += 1
        if (loudFrames.current >= FRAMES_ON) {
          duckStart()
        }
        return
      }
      loudFrames.current = 0
      if (rms < RMS_OFF) {
        if (duckingRef.current) {
          const now = Date.now()
          if (quietSince.current === 0) {
            quietSince.current = now
          } else if (now - quietSince.current >= QUIET_MS) {
            duckEnd('quiet')
          }
        }
        return
      }
      // 处于两阈值之间：保持现状（滞回），不动计时器也不清计时器
    },
    [duckStart, duckEnd],
  )

  useEffect(() => {
    const off = subscribeLevel(onSample)
    return off
  }, [subscribeLevel, onSample])

  /** 用户改音量（所有 UI 入口最终都到这里） */
  const setBase = useCallback(
    (v: number) => {
      const next = clampVolume(v)
      baseRef.current = next
      setBaseState(next)
      if (!duckingRef.current) {
        send(next)
        return
      }
      // 压低中：只记 base，不下发。若压到 0 说明用户主动静音，也就没有"可压"的余量了，
      // 直接结束下沉并下发 0（否则松口后会恢复成 30% 这种奇怪值）。
      if (next === 0) {
        duckingRef.current = false
        setDucking(false)
        send(0)
      }
    },
    [send],
  )

  // 运行时条件变化：关麦 / 关开关 / 离房 / 暂停 → 立即恢复
  useEffect(() => {
    loudFrames.current = 0
    quietSince.current = 0
    if (!enabled || !active || !micOn || paused) {
      duckEnd('cond-change')
    }
  }, [enabled, active, micOn, paused, duckEnd])

  // 进播放页/初始化时同步 base（GetState().volume 到了之后调用 setBase）
  useEffect(() => {
    if (!active) return
    const v = clampVolume(opts.initialBase)
    if (Math.abs(v - baseRef.current) > 0.5 && !duckingRef.current) {
      baseRef.current = v
      setBaseState(v)
      send(v)
    }
    // initialBase 只在进播放页时要读一次，后续由用户改动驱动
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [active])

  return { base, applied, ducking, setBase }
}
