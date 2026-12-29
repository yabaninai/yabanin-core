// SPDX-License-Identifier: Apache-2.0
// Dashboard npm notice collector: derives the contributing package set from a
// sourcemapped build of web/dashboard and delivers every contributing
// package's legal text byte-identically into dist/licenses/ so the notices
// accompany the built output (the nginx runtime stage ships dist/ only).
//
// Attribution and legal-file rules mirror scripts/release/dashboard_evidence.py
// exactly, so every delivered file is hash-bound to the RECORDED legal bytes:
//   - package attribution: leftmost node_modules/<name> segment of each
//     sourcemap source (PKG_IN_SOURCE in dashboard_evidence.py);
//   - legal files: DIRECT children of node_modules/<name>/ matching
//     LEGAL_RE below (the recorded contributing_packages rule);
//   - licence policy: ALLOWED_SPDX and the FORBIDDEN marker list are read
//     from scripts/quality/license_check.py (the repo's single policy
//     source); a missing, unallowed or forbidden-marker licence text fails
//     the build.
//
// Usage:
//   dashboard-notices.mjs --map-root DIR --out DIST/licenses [--verify]
// --map-root is a sourcemapped vite build of web/dashboard (reproduce with:
// cd web/dashboard && npx vite build --outDir DIR --sourcemap --manifest).
// Output is deterministic: two runs over the same inputs deliver identical
// bytes; the output directory is recreated from scratch on every run.
import { createHash } from 'node:crypto'
import { mkdirSync, readFileSync, readdirSync, rmSync, statSync, writeFileSync } from 'node:fs'
import path from 'node:path'
import { parseArgs } from 'node:util'

// Same rule as dashboard_evidence.LEGAL_RE: direct legal-file children only.
const LEGAL_NAME = /^(?:licen[cs]e|copying|notice|patents)(?:\.[^/]*)?$/i
// Same rule as dashboard_evidence.PKG_IN_SOURCE: leftmost package attribution.
const PKG_IN_SOURCE = /node_modules\/((?:@[^/]+\/)?[^/]+)/

function requireThat(condition, message) {
  if (!condition) throw new Error(message)
}

const hash = bytes => createHash('sha256').update(bytes).digest('hex')
const json = file => JSON.parse(readFileSync(file, 'utf8'))

function files(root, skip = () => false) {
  const result = []
  for (const entry of readdirSync(root, { withFileTypes: true })) {
    const file = path.join(root, entry.name)
    if (skip(file)) continue
    if (entry.isDirectory()) result.push(...files(file, skip))
    else if (entry.isFile()) result.push(file)
    else throw new Error(`unsupported file type: ${file}`)
  }
  return result.sort()
}

// --- licence policy, read from scripts/quality/license_check.py -------------

function loadPolicy(repo) {
  const file = path.join(repo, 'scripts/quality/license_check.py')
  const source = readFileSync(file, 'utf8')
  const allowed = new Set()
  const allowedBlock = /ALLOWED_SPDX = \{([^}]*)\}/.exec(source)
  requireThat(allowedBlock, 'cannot read the npm licence allowlist '
    + `(ALLOWED_SPDX) from scripts/quality/license_check.py (${file})`)
  for (const m of allowedBlock[1].matchAll(/"([^"]+)"/g)) allowed.add(m[1])
  requireThat(allowed.has('MIT') && allowed.has('ISC') && allowed.has('Apache-2.0'),
    'extracted ALLOWED_SPDX is missing known members; refusing to enforce '
    + 'an unreadable policy')
  const forbidden = []
  const forbiddenBlock = /(?:^|\n)FORBIDDEN = \[([\s\S]*?)\n\]/.exec(source)
  requireThat(forbiddenBlock, 'cannot read the forbidden marker list (FORBIDDEN) '
    + `from scripts/quality/license_check.py (${file})`)
  // Every re.compile() row in the block must parse: silently dropping one
  // would weaken the policy this build enforces.
  for (const line of forbiddenBlock[1].split('\n').filter(l => l.includes('re.compile('))) {
    const m = /\("([^"]+)",\s*re\.compile\(\s*(r?)("[^"]*"|'[^']*')\s*(?:,\s*(re\.[A-Za-z| ]+?))?\s*\)/
      .exec(line)
    requireThat(m, `unparsable FORBIDDEN marker entry in ${file}: ${line.trim()}`)
    // Word-boundary flag match: re.IGNORECASE must not be confused with
    // re.MULTILINE (which also contains the letter I).
    const flags = m[4] && /(^|[^A-Za-z])I([^A-Za-z]|$)/.test(m[4]) ? 'i' : ''
    forbidden.push([m[1], new RegExp(m[3].slice(1, -1), flags)])
  }
  requireThat(forbidden.length > 0, 'extracted FORBIDDEN marker list is empty; '
    + 'refusing to enforce an unreadable policy')
  return { allowed, forbidden, source: 'scripts/quality/license_check.py' }
}

// Same semantics as license_check.spdx_allowed: the WHOLE expression is
// parsed before it evaluates; OR/AND operators, parentheses, and WITH
// exceptions (always refused: they require explicit review) behave alike,
// leftover tokens make the expression invalid, and any parse error refuses
// the licence.
function spdxAllowed(policy, expr) {
  const tokens = String(expr).match(/\(|\)|[^\s()]+/g) || []
  let pos = 0
  const ident = /^[A-Za-z0-9][A-Za-z0-9.+:-]*$/
  const exception = /^[A-Za-z0-9][A-Za-z0-9.-]*$/
  function atom() {
    if (pos >= tokens.length) throw new Error('missing operand')
    const token = tokens[pos++]
    if (token === '(') {
      const value = disjunction()
      if (pos >= tokens.length || tokens[pos] !== ')') throw new Error('unclosed expression')
      pos++
      return value
    }
    if (!ident.test(token) || token === 'OR' || token === 'AND' || token === 'WITH') {
      throw new Error('invalid license operand')
    }
    if (pos < tokens.length && tokens[pos] === 'WITH') {
      pos++
      if (pos >= tokens.length || !exception.test(tokens[pos])) {
        throw new Error('missing exception identifier')
      }
      pos++
      return false
    }
    return policy.allowed.has(token)
  }
  function conjunction() {
    let value = atom()
    while (pos < tokens.length && tokens[pos] === 'AND') {
      pos++
      const right = atom()
      value = value && right
    }
    return value
  }
  function disjunction() {
    let value = conjunction()
    while (pos < tokens.length && tokens[pos] === 'OR') {
      pos++
      const right = conjunction()
      value = value || right
    }
    return value
  }
  try {
    const allowed = disjunction()
    return allowed && pos === tokens.length
  } catch {
    return false
  }
}

function forbiddenHits(policy, text) {
  return policy.forbidden.filter(([, rx]) => rx.test(text)).map(([label]) => label)
}

// --- build inputs ------------------------------------------------------------

function packageOrigins(mapFile, dashboard, asset, entry) {
  const map = json(mapFile)
  requireThat(map.version === 3 && [asset, path.basename(asset)].includes(map.file), `invalid source map: ${mapFile}`)
  requireThat(Array.isArray(map.sources) && (map.sources.length > 0 || /^src\/i18n\/[\w-]+\.json$/.test(entry?.src)), `missing sources: ${mapFile}`)
  const origins = new Set()
  for (const source of map.sources) {
    const local = path.relative(dashboard, path.resolve(path.dirname(mapFile), map.sourceRoot || '', source))
    if (local.startsWith('src/')) continue
    const match = PKG_IN_SOURCE.exec(local)
    requireThat(match, `unknown dashboard source: ${source}`)
    origins.add('node_modules/' + match[1])
  }
  return [...origins].sort()
}

function requireSameAsset(mapped, emitted, relative) {
  if (relative.endsWith('.js')) {
    const suffix = Buffer.from(`//# sourceMappingURL=${path.basename(relative)}.map\n`)
    requireThat(mapped.subarray(-suffix.length).equals(suffix), `missing source map trailer: ${relative}`)
    mapped = mapped.subarray(0, -suffix.length)
  }
  requireThat(mapped.equals(emitted), `emitted asset differs from mapped build: ${relative}`)
}

function checkedManifest(maps, emitted) {
  const manifest = Object.values(json(path.join(maps, '.vite/manifest.json')))
  requireThat(manifest.some(entry => entry.isEntry), 'missing Vite entry')
  for (const entry of manifest) {
    for (const asset of [entry.file, ...(entry.css || []), ...(entry.assets || [])]) {
      requireThat(emitted.includes(asset), `missing emitted asset: ${asset}`)
    }
  }
  return new Map(manifest.map(entry => [entry.file, entry]))
}

function emittedAssets(dashboard, dist, maps) {
  const emitted = files(dist, f => f === path.join(dist, 'licenses')).map(file => path.relative(dist, file))
  const mapped = files(maps, f => f === path.join(maps, '.vite')).map(file => path.relative(maps, file))
  const expected = emitted.concat(emitted.filter(f => f.endsWith('.js')).map(f => f + '.map')).sort()
  requireThat(JSON.stringify(expected) === JSON.stringify(mapped), 'emitted asset or source map set differs')
  const manifest = checkedManifest(maps, emitted)
  return emitted.map(relative => {
    const bytes = readFileSync(path.join(dist, relative))
    const twin = path.join(maps, relative)
    requireSameAsset(readFileSync(twin), bytes, relative)
    const packages = relative.endsWith('.js') ? packageOrigins(twin + '.map', dashboard, relative, manifest.get(relative)) : []
    return { path: relative, sha256: hash(bytes), packages }
  })
}

// --- notice collection -------------------------------------------------------

function safePackageName(name) {
  requireThat(typeof name === 'string' && name.length > 0, 'empty package name')
  const parts = name.split('/')
  requireThat(parts.length === 1 || (parts.length === 2 && parts[0].startsWith('@')),
    `unexpected package name shape: ${name}`)
  for (const [index, part] of parts.entries()) {
    // A scope segment starts with '@'; every segment body must otherwise
    // start alphanumeric, so '..' can never become a delivery path segment.
    const body = index === 0 && part.startsWith('@') ? part.slice(1) : part
    requireThat(body.length > 0 && /^[A-Za-z0-9][A-Za-z0-9._-]*$/.test(body),
      `unsafe package name segment: ${name}`)
  }
  return name
}

function notice(sourceRoot, origin, destination, copies) {
  const bytes = readFileSync(path.join(sourceRoot, origin))
  requireThat(bytes.toString().trim(), `empty legal file: ${origin}`)
  copies.set(destination, bytes)
  return { origin, path: destination, sha256: hash(bytes) }
}

function packageNotices(policy, dashboard, lock, origin, copies) {
  const dir = path.join(dashboard, origin)
  const { name, version } = json(path.join(dir, 'package.json'))
  requireThat(name === origin.split('node_modules/').at(-1), `package name mismatch: ${origin}`)
  safePackageName(name)
  requireThat(typeof version === 'string' && version.length && version === lock[origin]?.version,
    `missing or mismatched installed version: ${origin}`)
  const license = lock[origin]?.license
  requireThat(typeof license === 'string' && license.length, `missing lockfile licence identifier: ${origin}`)
  requireThat(spdxAllowed(policy, license),
    `licence ${license} of ${name} is not on the repo's allowed SPDX list (${policy.source})`)
  // Direct children only, exactly the recorded contributing_packages rule:
  // a legal text outside that rule has no recorded bytes to bind delivery to.
  const legal = readdirSync(dir).filter(entry => LEGAL_NAME.test(entry)
    && statSync(path.join(dir, entry)).isFile()).sort()
  requireThat(legal.length, `missing legal text: ${origin}`)
  if (name === 'lucide-react') {
    // The ISC/Feather attribution lives in LICENSE; without it the delivery
    // cannot carry the required attribution.
    requireThat(legal.includes('LICENSE'),
      'missing Lucide ISC / Feather MIT attribution: '
      + `${origin}/LICENSE is absent`)
    const lucideLicense = readFileSync(path.join(dir, 'LICENSE'), 'utf8')
    requireThat(lucideLicense.includes('ISC License') && lucideLicense.includes('Feather (MIT)') && lucideLicense.includes('Cole Bemis'),
      'missing Lucide ISC / Feather MIT attribution')
  }
  return {
    name,
    version,
    origin,
    license,
    notices: legal.map(basename => {
      const relative = `${origin}/${basename}`
      const bytes = readFileSync(path.join(dashboard, relative))
      requireThat(bytes.toString().trim(), `empty legal file: ${relative}`)
      const hits = forbiddenHits(policy, bytes.toString())
      requireThat(hits.length === 0,
        `forbidden licence marker (${hits.join(', ')}) in ${relative} `
        + `(${policy.source})`)
      // Delivered byte-identically under its own package name; the delivery
      // manifest binds this path's sha256 to the recorded legal bytes.
      const destination = ['packages', name, basename].join('/')
      copies.set(destination, bytes)
      return { origin: relative, path: destination, sha256: hash(bytes) }
    }),
  }
}

function designRecord(repo, dashboard, assets, dist) {
  const origin = 'design/astra-tokens.css'
  const bytes = readFileSync(path.join(repo, origin))
  const importer = readFileSync(path.join(dashboard, 'src/index.css'), 'utf8')
  requireThat(/@import\s+['"]\.\.\/\.\.\/\.\.\/design\/astra-tokens\.css['"]/.test(importer), 'missing design token import')
  const declarations = [...bytes.toString().matchAll(/(--astra-[\w-]+)\s*:/g)].map(m => m[1])
  requireThat(declarations.length > 0, 'missing design token declarations')
  const emitted = assets.filter(a => a.path.endsWith('.css')).map(a => a.path)
  const css = emitted.map(file => readFileSync(path.join(dist, file), 'utf8')).join('\n')
  const names = new Set([...css.matchAll(/(--astra-[\w-]+)\s*:/g)].map(m => m[1]))
  requireThat(declarations.every(name => names.has(name)), 'missing emitted design tokens')
  return { origin, sha256: hash(bytes), stylesheets: emitted }
}

function expectedPayload(policy, dashboard, dist, maps) {
  const repo = path.resolve(dashboard, '../..')
  const assets = emittedAssets(dashboard, dist, maps)
  const origins = [...new Set(assets.flatMap(asset => asset.packages))].sort()
  requireThat(origins.includes('node_modules/lucide-react'), 'missing Lucide source contribution')
  const copies = new Map()
  const lock = json(path.join(dashboard, 'package-lock.json')).packages
  const packages = origins.map(origin => packageNotices(policy, dashboard, lock, origin, copies))
  const notices = ['LICENSE', 'NOTICE', 'LICENSING.md'].map(f => notice(repo, f, 'project/' + f, copies))
  const design = designRecord(repo, dashboard, assets, dist)
  const inventory = {
    schema: 1,
    licence_policy: policy.source,
    assets,
    packages,
    project: { notices, design },
  }
  copies.set('inventory.json', Buffer.from(JSON.stringify(inventory, null, 2) + '\n'))
  return copies
}

function verify(out, payload) {
  const delivered = files(out).map(f => path.relative(out, f))
  requireThat(JSON.stringify(delivered) === JSON.stringify([...payload.keys()].sort()), 'delivered notice file set differs')
  for (const [file, bytes] of payload) {
    requireThat(readFileSync(path.join(out, file)).equals(bytes), `notice or inventory hash mismatch: ${file}`)
  }
}

function main() {
  const { values } = parseArgs({ options: {
    'map-root': { type: 'string' }, out: { type: 'string' }, verify: { type: 'boolean' },
  } })
  requireThat(values['map-root'] && values.out, 'usage: dashboard-notices.mjs --map-root DIR --out DIST/licenses [--verify]')
  const out = path.resolve(values.out)
  requireThat(path.basename(out) === 'licenses', 'output directory must be named licenses')
  const dashboard = process.cwd()
  const policy = loadPolicy(path.resolve(dashboard, '../..'))
  const payload = expectedPayload(policy, dashboard, path.dirname(out), path.resolve(values['map-root']))
  if (!values.verify) {
    // Recreate from scratch: a package that stopped contributing must not
    // leave a stale delivered notice behind.
    rmSync(out, { recursive: true, force: true })
    mkdirSync(out, { recursive: true })
    for (const [file, bytes] of payload) {
      const target = path.join(out, file)
      mkdirSync(path.dirname(target), { recursive: true })
      writeFileSync(target, bytes)
    }
  }
  verify(out, payload)
}

export { LEGAL_NAME, PKG_IN_SOURCE, forbiddenHits, loadPolicy, spdxAllowed }

if (process.argv[1] && import.meta.url === new URL(`file://${process.argv[1]}`).href) {
  main()
}
