// Tests for src/lib/format.ts time display: drivers that cannot
// report a folder mtime (S3 CommonPrefixes, Dropbox folders) leave
// the Go zero value "0001-01-01T00:00:00Z", which must render as
// '—', never "1-01-01 08:05".
// Run: node --test frontend/tests/format.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { formatTime, formatDate, formatRelativeTime, hasValidTime, formatQuotaAbbrev, formatQuotaPair } from '../src/lib/format.ts'

test('zero / empty / invalid times display as —', () => {
  for (const bad of ['0001-01-01T00:00:00Z', '', undefined, null, 'not-a-date']) {
    assert.equal(formatTime(bad), '—')
    assert.equal(formatDate(bad), '—')
    assert.equal(formatRelativeTime(bad), '—')
    assert.equal(hasValidTime(bad), false)
  }
})

test('real times still format', () => {
  assert.equal(formatDate('2026-12-17T10:00:00Z').startsWith('2026-12-1'), true)
  assert.notEqual(formatTime('2026-12-17T10:00:00Z'), '—')
  assert.equal(hasValidTime('2026-12-17T10:00:00Z'), true)
})

test('quota abbrev for sidebar line 2 (批3)', () => {
  const GB = 1024 ** 3
  const TB = 1024 ** 4
  assert.equal(formatQuotaPair(8.1 * GB, 10 * GB), '8.1/10G')
  assert.equal(formatQuotaPair(291 * GB, 512 * GB), '291/512G')
  assert.equal(formatQuotaPair(820 * GB, 2 * TB), '820G/2T')
  assert.equal(formatQuotaPair(236 * GB, 1 * TB), '236G/1T')
  assert.equal(formatQuotaAbbrev(1.2 * TB), '1.2T')
  assert.equal(formatQuotaAbbrev(512 * 1024 ** 2), '512M')
  assert.equal(formatQuotaAbbrev(-1), '—')
})
