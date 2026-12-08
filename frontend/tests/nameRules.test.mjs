// Tests for src/lib/nameRules.ts (v0.72.10: Caps illegalChars /
// reservedNames 事前校验).
// Run: node --test frontend/tests/nameRules.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { validateName, nameRuleHint } from '../src/lib/nameRules.ts'

const onedrive = {
  illegalChars: '"/\\:*?<>|',
  reservedNames: ['CON', 'PRN', 'AUX', 'NUL', 'COM1', 'LPT1'],
}

test('illegal chars are rejected with the char named', () => {
  assert.match(validateName('a:b.txt', onedrive), /不能含 :/)
  assert.match(validateName('a?b', onedrive), /不能含 \?/)
  assert.equal(validateName('正常名字.txt', onedrive), null)
})

test('reserved names rejected case-insensitively, with extension too', () => {
  assert.match(validateName('CON', onedrive), /保留名/)
  assert.match(validateName('con.txt', onedrive), /保留名/)
  assert.equal(validateName('CONSOLE.txt', onedrive), null)
})

test('no caps: only empty and slash are rejected', () => {
  assert.match(validateName('', null), /不能为空/)
  assert.match(validateName('a/b', null), /不能含 \//)
  assert.equal(validateName('a:b', null), null)
  assert.equal(validateName('CON', { illegalChars: '/' }), null)
})

test('hint only when caps carry extra rules', () => {
  assert.match(nameRuleHint(onedrive), /不能含/)
  assert.match(nameRuleHint(onedrive), /保留名/)
  assert.equal(nameRuleHint({ illegalChars: '/' }), '')
  assert.equal(nameRuleHint(null), '')
  assert.equal(nameRuleHint(undefined), '')
})
