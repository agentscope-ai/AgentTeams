const test = require('node:test')
const assert = require('node:assert/strict')
const fs = require('node:fs')
const watch = require('../shared/lib/run_output_changes.cjs')

test('a timed out snapshot only drops the affected command', { skip: process.platform !== 'linux' }, t => {
  const root = fs.mkdtempSync('/tmp/output-')
  t.after(() => fs.rmSync(root, { recursive: true, force: true }))
  const changes = watch(root)
  changes.start('slow', true)
  fs.writeFileSync(root + '/old', 'previous')
  let now = 0
  const clock = t.mock.method(performance, 'now', () => now += 100)
  assert.deepEqual(changes.finish('slow', true), [])
  clock.mock.restore()
  changes.start('next', true)
  fs.writeFileSync(root + '/new', 'current')
  assert.deepEqual(changes.finish('next', true), ['new'])
})

test('the task output may be created by the first command', { skip: process.platform !== 'linux' }, t => {
  const dir = fs.mkdtempSync('/tmp/output-')
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }))
  const root = dir + '/output'
  const changes = watch(root)
  changes.start('init', true)
  fs.mkdirSync(root)
  fs.writeFileSync(root + '/old', 'previous')
  assert.deepEqual(changes.finish('init', true), [])
  changes.start('next', true)
  fs.writeFileSync(root + '/new', 'current')
  assert.deepEqual(changes.finish('next', true), ['new'])
})

test('trees beyond the depth limit still disable the observer', { skip: process.platform !== 'linux' }, t => {
  const root = fs.mkdtempSync('/tmp/output-')
  t.after(() => fs.rmSync(root, { recursive: true, force: true }))
  const changes = watch(root)
  fs.mkdirSync(root + '/x'.repeat(17), { recursive: true })
  const clock = t.mock.method(performance, 'now', () => 0)
  changes.start('deep', true)
  clock.mock.restore()
  assert.deepEqual(changes.finish('deep', true), [])
  fs.renameSync(root + '/x', root + '/.ignored')
  changes.start('next', true)
  fs.writeFileSync(root + '/new', 'current')
  assert.deepEqual(changes.finish('next', true), [])
})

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

test('reports restored-time writes without reporting chmod or touch', { skip: process.platform !== 'linux' }, t => {
  const root = fs.mkdtempSync('/tmp/output-')
  t.after(() => fs.rmSync(root, { recursive: true, force: true }))
  for (const name of ['1', 'attr', '2', 'clock']) {
    fs.writeFileSync(root + '/' + name, 'abc')
    fs.utimesSync(root + '/' + name, 100, 100)
  }
  const changes = watch(root)
  changes.start('a', true)
  fs.writeFileSync(root + '/2', 'xyz')
  fs.utimesSync(root + '/2', 100, 100)
  fs.chmodSync(root + '/attr', 0o400)
  fs.utimesSync(root + '/clock', 100, 100)
  assert.deepEqual(changes.finish('a', true), ['2'])
  changes.start('b', true)
  assert.deepEqual(changes.finish('b', true), [])
})
