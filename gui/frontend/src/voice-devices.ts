/**
 * voice-devices.ts —— 语音设备枚举与热插拔（T07 / P0-B7 / US-9）。
 *
 * 约定（§3.5）：
 *   - 列表首项恒为 { deviceId: '', label: '系统默认' }；
 *   - 未授权前 label 可能为空，此时用「麦克风 2」「扬声器 1」这类序号占位，不弹窗补救；
 *   - 扬声器下拉的可见性由 `sinkIdSupported()` 决定（Q2：不支持就**不渲染**，不是置灰）；
 *   - 选中设备消失时 `pickFallback` 返回 ''（= 系统默认），调用方负责"清字段 + 持久化 + 一次性提示"。
 */

export interface VoiceDevice {
  deviceId: string
  label: string
}

export interface VoiceDeviceLists {
  mics: VoiceDevice[]
  speakers: VoiceDevice[]
}

/** 系统默认项的 deviceId 约定：空串（与 config.json 的 "" 语义一致）。 */
export const DEFAULT_DEVICE_ID = ''

/** 当前环境是否支持切换输出设备（Q2：不支持就不渲染扬声器下拉）。 */
export function sinkIdSupported(): boolean {
  return typeof HTMLMediaElement !== 'undefined' && 'setSinkId' in HTMLMediaElement.prototype
}

function numberedFallback(base: string, index: number): string {
  // 0 是「系统默认」，真实设备从 1 开始编号
  return `${base} ${index + 1}`
}

/**
 * 列设备。永远返回「系统默认」+ 实际设备，调用方不需要再拼首项。
 * 权限未授予时 label 为空串，这里补一个序号占位（浏览器行为，不弹窗补救）。
 */
export async function listDevices(): Promise<VoiceDeviceLists> {
  const fallback: VoiceDeviceLists = {
    mics: [{ deviceId: DEFAULT_DEVICE_ID, label: '系统默认' }],
    speakers: [{ deviceId: DEFAULT_DEVICE_ID, label: '系统默认' }],
  }
  const md: MediaDevices | undefined = typeof navigator !== 'undefined' ? navigator.mediaDevices : undefined
  if (!md?.enumerateDevices) {
    return fallback
  }
  try {
    const all = await md.enumerateDevices()
    const mics: VoiceDevice[] = [{ deviceId: DEFAULT_DEVICE_ID, label: '系统默认' }]
    const speakers: VoiceDevice[] = [{ deviceId: DEFAULT_DEVICE_ID, label: '系统默认' }]
    all.forEach((d) => {
      if (!d.deviceId || d.deviceId === 'default') {
        // "default"/"communications" 这类聚合项由「系统默认」代表，不重复列出
        return
      }
      if (d.kind === 'audioinput') {
        mics.push({
          deviceId: d.deviceId,
          label: d.label || numberedFallback('麦克风', mics.length),
        })
      } else if (d.kind === 'audiooutput') {
        speakers.push({
          deviceId: d.deviceId,
          label: d.label || numberedFallback('扬声器', speakers.length),
        })
      }
    })
    return { mics, speakers }
  } catch {
    return fallback
  }
}

/** 监听设备热插拔；返回注销函数。 */
export function onDeviceChange(cb: () => void): () => void {
  if (typeof navigator === 'undefined' || !navigator.mediaDevices?.addEventListener) {
    return () => undefined
  }
  const handler = () => cb()
  navigator.mediaDevices.addEventListener('devicechange', handler)
  return () => navigator.mediaDevices.removeEventListener('devicechange', handler)
}

/**
 * 选中项消失时回退：还在列表里就保持，不在就回 ''（系统默认）。
 * emptyAsDefault=true 时把 '' 也当成合法选择（系统默认永远存在）。
 */
export function pickFallback(selected: string, list: VoiceDevice[]): string {
  if (selected === DEFAULT_DEVICE_ID) return DEFAULT_DEVICE_ID
  return list.some((d) => d.deviceId === selected) ? selected : DEFAULT_DEVICE_ID
}
