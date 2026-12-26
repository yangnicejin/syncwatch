/**
 * room-code.ts —— 自定义房间名规则（Issue #17）。
 *
 * 规则与服务端（server/main.go）完全一致：
 *   1. 去掉首尾空白后，1~6 个 Unicode 字符（中文一个字算 1 个字符，按 code point 计数）；
 *   2. 仅允许汉字、英文字母（大小写均可，统一转大写后入库）和数字 0-9；
 *   3. 英文房间名大小写不敏感。
 *
 * 纯函数、无 DOM 依赖，方便在 Node 里直接单测；组件只负责通过 onChange/onCompositionEnd
 * 把"正在输入的原始文本"喂进来，并在 composition 期间不触碰输入框的原始状态（避免 IME 被打断）。
 */

/** 房间名规则文案，与服务端 invalidRoomCodeMsg 保持一致。 */
export const INVALID_ROOM_CODE_MSG = '房间名最多 6 个字符，仅支持中文、英文字母和数字'

/** 最多允许的字符数（按 Unicode code point 计）。 */
export const MAX_ROOM_CODE_LEN = 6

/** 合法字符：汉字（\p{Script=Han}）、ASCII A-Z、0-9。 */
const VALID_ROOM_CHAR = /^[\p{Script=Han}A-Z0-9]$/u

/** 浏览器是否支持 Unicode 属性转义（WebView2/Chromium 都支持，这里只做兜底）。 */
const HAS_UNICODE_PROPS = (() => {
  try {
    new RegExp('\\p{Script=Han}', 'u') // eslint-disable-line no-new
    return true
  } catch {
    return false
  }
})()

/** 不含 \p 时的保守兜底：返回 true 仅当字符"可能是汉字"，用于校验失败时的提示。 */
function looksLikeHanFallback(ch: string): boolean {
  const cp = ch.codePointAt(0) || 0
  return (
    (cp >= 0x4e00 && cp <= 0x9fff) ||
    (cp >= 0x3400 && cp <= 0x4dbf) ||
    (cp >= 0xf900 && cp <= 0xfaff) ||
    (cp >= 0x20000 && cp <= 0x2ebef)
  )
}

function isAllowedChar(ch: string): boolean {
  if (HAS_UNICODE_PROPS) return VALID_ROOM_CHAR.test(ch)
  return /^[A-Z0-9]$/.test(ch) || looksLikeHanFallback(ch)
}

/** 按 Unicode code point 拆字符（emoji 等用 Array.from 拆开，不让代理对算两个字符）。 */
export function charsOf(s: string): string[] {
  return Array.from(s || '')
}

/** 规范化：去掉首尾空白，并把 ASCII a-z 转成 A-Z（与服务器 normalizeRoomCode 一致）。 */
export function normalizeRoomCode(raw: string): string {
  const s = (raw || '').trim()
  let out = ''
  for (const ch of charsOf(s)) {
    const code = ch.codePointAt(0) || 0
    out += code >= 0x61 && code <= 0x7a ? String.fromCharCode(code - (0x61 - 0x41)) : ch
  }
  return out
}

/**
 * 校验已规范化的房间名（与服务器 validateRoomCode 一致）。
 * 返回 null 表示合法，否则返回给用户看的提示文案。
 */
export function validateRoomCode(code: string): string | null {
  const chars = charsOf(code || '')
  if (chars.length < 1 || chars.length > MAX_ROOM_CODE_LEN) return INVALID_ROOM_CODE_MSG
  for (const ch of chars) {
    if (!isAllowedChar(ch)) return INVALID_ROOM_CODE_MSG
  }
  return null
}

/** 返回去掉"输入到一半的空白"后的原始长度提示：用于输入框下方「已输入 n/6」。 */
export function roomCodeLength(raw: string): number {
  return charsOf(normalizeRoomCode(raw)).length
}

/**
 * 过滤掉不可能合法的字符（只用于输入法合成结束 / 粘贴 / 程序赋值时兜底，
 * 绝不在 IME 合成期间调用 —— 那会把 pinyin 当非法字符直接删掉，中文就打不出来了）。
 * 允许的字符保留原大小写，写进输入框后由 CSS text-transform 显示为大写。
 */
export function filterRoomCodeChars(raw: string): string {
  let out = ''
  for (const ch of charsOf(raw || '')) {
    if (isAllowedChar(normalizeRoomCode(ch))) out += ch
  }
  return out
}
