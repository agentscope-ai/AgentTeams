// Snapshot at the native callback, before queuing any asynchronous Matrix I/O.
// Only the prepared task output is eligible. No file contents or shell parsing.
const fs = require('node:fs')
const { isAbsolute, resolve } = require('node:path')

module.exports = function outputChanges(root) {
  if (!root || !isAbsolute(root) || resolve(root) === '/' || process.platform !== 'linux') return
  const active = new Set()
  const oversized = Symbol('oversized output tree')
  let before, ticket, disabled = false
  // Keep the synchronous native boundary. Unavailable optional observation
  // falls back to the existing metadata comparison.
  function evidence(request) {
    try {
      const result = require('node:child_process').spawnSync('python3',
        [resolve(__dirname, 'run_file_activity.py')], {
          input: JSON.stringify(request), encoding: 'utf8', timeout: 200,
          killSignal: 'SIGKILL', maxBuffer: 256 * 1024,
        })
      if (result.status === 0) return JSON.parse(result.stdout)
    } catch { /* optional evidence */ }
  }
  function collect() {
    const previous = ticket
    ticket = undefined
    if (!previous) return new Set()
    const paths = evidence({ operation: 'collect', ...previous })
    return new Set(Array.isArray(paths) ? paths : [])
  }
  function scan() {
    if (disabled) return
    const deadline = performance.now() + 15
    const files = new Map()
    let count = 0
    function visit(dir, prefix, depth) {
      if (depth > 16) throw oversized
      const fd = fs.openSync(dir, fs.constants.O_RDONLY | fs.constants.O_DIRECTORY | fs.constants.O_NOFOLLOW)
      try {
        const parent = '/proc/self/fd/' + fd
        const stream = fs.opendirSync(parent)
        try {
          for (let entry; (entry = stream.readSync());) {
            if (++count > 512) throw oversized
            if (performance.now() >= deadline) throw Error('timeout')
            const name = entry.name
            if (/^\.|[\x00-\x1f\uFFFD]|(?:~|\.tmp|\.pyc|\.swp)$/.test(name)) continue
            const path = prefix + name
            const child = parent + '/' + name
            if (entry.isDirectory()) {
              if (!['node_modules', '__pycache__', 'vendor', 'target', 'dist', 'build'].includes(name))
                visit(child, path + '/', depth + 1)
            } else if (entry.isFile()) {
              const s = fs.lstatSync(child, { bigint: true })
              if (s.isFile() && s.nlink === 1n) files.set(path, [s.ino, s.size, s.mtimeNs])
            }
          }
        } finally { stream.closeSync() }
      } finally { fs.closeSync(fd) }
    }
    try { visit(root, '', 0); return files } catch (error) {
      // A timeout or a missing output directory can recover on the next command.
      if (error === oversized) disabled = true
    }
  }
  return {
    start(key, command) {
      if (!key || active.has(key)) return
      if (ticket) collect()
      before = command && !active.size ? scan() : undefined
      if (before?.size) {
        const observation = evidence({ operation: 'observe', project: root })
        if (observation?.ticket) ticket = { ticket: observation.ticket, paths: observation.order }
      }
      active.add(key)
    },
    finish(key, success) {
      if (!active.delete(key)) return []
      const written = collect()
      const previous = before
      before = undefined
      const after = success && previous && scan()
      if (!after) return []
      return [...after].filter(([p, v]) => written.has(p) || v.some((x, i) => previous.get(p)?.[i] !== x))
        // Match Python's (mtime_ns, path) order before truncation. UTF-8 byte
        // order follows Unicode code points, unlike JavaScript's UTF-16 order.
        .sort(([pathA, a], [pathB, b]) => Number(a[2] - b[2]) ||
          Buffer.compare(Buffer.from(pathA), Buffer.from(pathB)))
        .slice(-32).map(([p]) => p)
    },
  }
}
