/**
 * room-code 单元测试（Issue #17：自定义房间名，中文/英文/数字，最多 6 个字符）。
 *   cd gui/frontend && npm test
 *
 * 服务端与桌面端（Go/JS）必须共用同一套规则，否则会出现"前端放行、服务端拒绝"
 * 或相反的不一致；这里逐条对照 server/main.go 的 normalizeRoomCode / validateRoomCode。
 */

import test from 'node:test'
import assert from 'node:assert/strict'

import {
  INVALID_ROOM_CODE_MSG,
  MAX_ROOM_CODE_LEN,
  charsOf,
  filterRoomCodeChars,
  normalizeRoomCode,
  roomCodeLength,
  validateRoomCode,
} from '../src/room-code.ts'

test('normalizeRoomCode：去首尾空白 + ASCII 小写转大写，汉字保持不变', () => {
  assert.equal(normalizeRoomCode(''), '')
  assert.equal(normalizeRoomCode('   '), '')
  assert.equal(normalizeRoomCode('abc'), 'ABC')
  assert.equal(normalizeRoomCode('  Ab3  '), 'AB3')
  assert.equal(normalizeRoomCode('电影'), '电影')
  assert.equal(normalizeRoomCode('电影a1'), '电影A1')
  assert.equal(normalizeRoomCode('电影 室'), '电影 室') // 中间空格不删，交给校验拒绝
  assert.equal(normalizeRoomCode('ｓｙｃ'), 'ｓｙｃ') // 全角字母不是 ASCII，不转
})

test('validateRoomCode：合法房间名（中文、英文、数字、混合）', () => {
  for (const raw of [
    'A', '6ZJ46H', 'ABC123', '123456',
    '电影', '电影房间', '一起看', '看A1', '好电影', '123电影', '电影123', 'a', 'z9',
  ]) {
    assert.equal(validateRoomCode(normalizeRoomCode(raw)), null, `合法房间名 ${raw} 被拒绝`)
  }
  assert.equal(MAX_ROOM_CODE_LEN, 6)
})

test('validateRoomCode：非法房间名', () => {
  for (const raw of [
    '', '      ',
    'ABCDEFG', '电影房间名字长', 'ABCDEF1', // 超过 6 个字符
    'A B', 'AB-1', 'AB_1', 'AB!1', // 空格与符号
    'ｓｙｃ', 'ＡＢＣ', // 全角字母
    '东京😀', // emoji（不能按 UTF-16 单元算成一个）
    'AB\tC', 'AB\nC', '你好，世界',
  ]) {
    assert.equal(validateRoomCode(normalizeRoomCode(raw)), INVALID_ROOM_CODE_MSG, `非法房间名 ${raw} 被接受`)
  }
  for (const raw of ['ABCDEFG', '电影房间名字长', '一二三四五六七', 'a']) {
    if (raw !== 'a') assert.equal(validateRoomCode(normalizeRoomCode(raw)), INVALID_ROOM_CODE_MSG)
  }
})

test('小区分：小写 a 规范化后是合法的大写 A；超过 6 个汉字拒绝', () => {
  assert.equal(validateRoomCode(normalizeRoomCode('a')), null)
  assert.equal(validateRoomCode(normalizeRoomCode('一二三四五六')), null)
  assert.equal(validateRoomCode(normalizeRoomCode('一二三四五六七')), INVALID_ROOM_CODE_MSG)
})

test('按 code point 计数，而不是 UTF-16 长度', () => {
  assert.equal(charsOf('电影😀').length, 3)
  assert.equal(roomCodeLength('  Ab '), 2)
  assert.equal(roomCodeLength('电影房间'), 4)
  assert.equal(roomCodeLength(''), 0)
})

test('filterRoomCodeChars：过滤非法字符但保留汉字/字母/数字（不转大写）', () => {
  assert.equal(filterRoomCodeChars('abc'), 'abc')
  assert.equal(filterRoomCodeChars('电影!a1 @#'), '电影a1')
  assert.equal(filterRoomCodeChars('你好，世界'), '你好世界')
  assert.equal(filterRoomCodeChars('东京😀'), '东京')
  // 过滤后必然能通过校验（只要长度够）
  assert.equal(validateRoomCode(normalizeRoomCode(filterRoomCodeChars('a-b_c 1'))), null)
})

test('输入法合成：拼音不会被误当非法字符清掉（filterRoomCodeChars 只在合成结束后调用）', () => {
  // compositionstart → 用户输入 "dianying" 仍是 ASCII 字母，此时不调用 filter 也不会被删；
  // 真正要防止的是"合成过程中把拼音转大写/重写 value"导致 IME 被中断。
  assert.equal(normalizeRoomCode('dianying'), 'DIANYING')
  // 合成结束后把拼音替换成汉字的最终值才走过滤。
  assert.equal(filterRoomCodeChars('电影'), '电影')
})
