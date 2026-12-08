// Tests for src/lib/storageClass.ts (v0.72.10: S3 storage
// class plain-language labels + list badge).
// Run: node --test frontend/tests/storageClass.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { storageClassLabel, storageClassBadge } from '../src/lib/storageClass.ts'

test('known classes map to plain language', () => {
  assert.equal(storageClassLabel('STANDARD'), '标准')
  assert.equal(storageClassLabel('STANDARD_IA'), '低频访问（IA）')
  assert.equal(storageClassLabel('ONEZONE_IA'), '单区低频访问')
  assert.equal(storageClassLabel('INTELLIGENT_TIERING'), '智能分层')
  assert.equal(storageClassLabel('GLACIER_IR'), '冰川即时检索（GIR）')
  assert.equal(storageClassLabel('GLACIER'), '冰川灵活检索')
  assert.equal(storageClassLabel('DEEP_ARCHIVE'), '深度归档（GDA）')
  assert.equal(storageClassLabel('REDUCED_REDUNDANCY'), '低冗余')
})

test('unknown values pass through verbatim, empty stays empty', () => {
  assert.equal(storageClassLabel('ARCHIVE_CUSTOM'), 'ARCHIVE_CUSTOM')
  assert.equal(storageClassLabel(''), '')
  assert.equal(storageClassLabel(undefined), '')
})

test('badge only for non-standard classes', () => {
  assert.equal(storageClassBadge('STANDARD'), '')
  assert.equal(storageClassBadge(''), '')
  assert.equal(storageClassBadge(undefined), '')
  assert.equal(storageClassBadge('STANDARD_IA'), 'IA')
  assert.equal(storageClassBadge('GLACIER_IR'), 'GIR')
  assert.equal(storageClassBadge('DEEP_ARCHIVE'), 'GDA')
  assert.equal(storageClassBadge('ARCHIVE_CUSTOM'), 'ARCHIVE_CUSTOM')
})
