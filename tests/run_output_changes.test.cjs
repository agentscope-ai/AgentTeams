const test = require('node:test')
const assert = require('node:assert/strict')
const fs = require('node:fs')
const watch = require('../shared/lib/run_output_changes.cjs')

test('same-time writes match Python path order before selecting the last 32', { skip: process.platform !== 'linux' }, t => {
  const root = fs.mkdtempSync('/tmp/output-')
  t.after(() => fs.rmSync(root, { recursive: true, force: true }))
  const changes = watch(root)
  changes.start('batch', true)
  // Unicode code point order, including a pair that UTF-16 would reverse.
  const names = [...Array.from({ length: 38 }, (_, i) => 'f' + String(i).padStart(2, '0')), '中文', 'Ａ', '𐐀']
  for (const name of [...names].reverse()) {
    fs.writeFileSync(root + '/' + name, 'output')
    fs.utimesSync(root + '/' + name, 1700000000, 1700000000)
  }
  fs.writeFileSync(root + '/00-newest', 'newer')
  fs.utimesSync(root + '/00-newest', 1700000001, 1700000001)
  assert.deepEqual(changes.finish('batch', true), [...names.slice(-31), '00-newest'])
})

test('only successful isolated writes are attributed', { skip: process.platform !== 'linux' }, t => {
  const root = fs.mkdtempSync('/tmp/output-')
  t.after(() => fs.rmSync(root, { recursive: true, force: true }))
  const changes = watch(root)
  changes.start('a', true)
  fs.mkdirSync(root + '/src')
  fs.symlinkSync('/etc', root + '/link')
  fs.writeFileSync(root + '/.env', 'ignore')
  fs.writeFileSync(root + '/src/hello', 'a')
  assert.deepEqual(changes.finish('a', true), ['src/hello'])
  changes.start('b', true)
  changes.start('edit', false)
  fs.writeFileSync(root + '/src/hello', 'longer')
  assert.deepEqual(changes.finish('edit', true), [])
  assert.deepEqual(changes.finish('b', true), [])
  changes.start('c', true)
  fs.writeFileSync(root + '/another', 'failed')
  assert.deepEqual(changes.finish('c', false), [])
  assert.equal(watch('/'), undefined)
  assert.equal(watch('relative'), undefined)
})
