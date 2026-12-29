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
//   - licence policy: ALLOWED_SPDX and the FORBIDDEN/PERMISSIVE marker
//     lists are read from scripts/quality/license_check.py (the repo's
//     single policy source, parsed with explicitly accepted regex flags);
//     a missing, unallowed, forbidden-marker or permissive-statement-free
//     licence text fails the build.
//   - nested attribution: a source under node_modules/A/node_modules/B is
//     attributed to A only when B is byte-identical (name, version,
//     legal-file hashes) to a directly attributed package whose notice is
//     delivered; a nested-only dependency fails closed.
//
// Usage:
//   dashboard-notices.mjs --map-root DIR --out DIST/licenses [--verify]
// --map-root is a sourcemapped vite build of web/dashboard (reproduce with:
// cd web/dashboard && npx vite build --outDir DIR --sourcemap --manifest).
// Output is deterministic: two runs over the same inputs deliver identical
// bytes; the output directory is recreated from scratch on every run.
import { createHash } from 'node:crypto'
import { existsSync, mkdirSync, readFileSync, readdirSync, rmSync, statSync, writeFileSync } from 'node:fs'
import path from 'node:path'
import { parseArgs } from 'node:util'

// Same rule as dashboard_evidence.LEGAL_RE: direct legal-file children only.
const LEGAL_NAME = /^(?:licen[cs]e|copying|notice|patents)(?:\.[^/]*)?$/i
// Same rule as dashboard_evidence.PKG_IN_SOURCE: leftmost package attribution.
const PKG_IN_SOURCE = /node_modules\/((?:@[^/]+\/)?[^/]+)/
// All node_modules/<name> segments of one source (nested-origin detection).
const PKG_SEGMENTS = /node_modules\/((?:@[^/]+\/)?[^/]+)/g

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

// Explicit flag tokens only: a future re.IGNORECASE-style flag must never
// silently degrade a marker scan to case-sensitive, and any unknown token
// fails instead of being dropped.
function regexFlags(expr, list, file, line) {
  if (expr === undefined) return ''
  const flags = new Set()
  for (const token of expr.split('|')) {
    const name = token.trim()
    if (name === 're.I' || name === 're.IGNORECASE') flags.add('i')
    else throw new Error(`unsupported regex flag ${JSON.stringify(name)} in the `
      + `${list} list of ${file}: ${line}`)
  }
  return [...flags].join('')
}

// Every non-comment row must parse, and every regex flag must be accepted
// explicitly: silently dropping a row or a flag would weaken the policy
// this build enforces.
function markerList(source, file, name) {
  const block = new RegExp(`(?:^|\\n)${name} = \\[([\\s\\S]*?)\\n\\]`).exec(source)
  requireThat(block, `cannot read the ${name} marker list from `
    + `scripts/quality/license_check.py (${file})`)
  const markers = []
  for (const line of block[1].split('\n')) {
    const entry = line.trim()
    if (!entry || entry.startsWith('#')) continue
    const m = /\("([^"]+)",\s*re\.compile\(\s*(r?)("[^"]*"|'[^']*')\s*(?:,\s*([^)]+?))?\s*\)/
      .exec(entry)
    requireThat(m, `unparsable ${name} marker entry in ${file}: ${entry}`)
    markers.push([m[1], new RegExp(m[3].slice(1, -1), regexFlags(m[4], name, file, entry))])
  }
  return markers
}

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
  const forbidden = markerList(source, file, 'FORBIDDEN')
  requireThat(forbidden.length > 0, 'extracted FORBIDDEN marker list is empty; '
    + 'refusing to enforce an unreadable policy')
  const permissive = markerList(source, file, 'PERMISSIVE')
  requireThat(permissive.length > 0, 'extracted PERMISSIVE marker list is empty; '
    + 'refusing to enforce an unreadable policy')
  return { allowed, forbidden, permissive, source: 'scripts/quality/license_check.py' }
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
  const operators = new Set(['OR', 'AND', 'WITH'])
  // WITH exceptions are always refused: they require explicit review.
  function refusedException() {
    pos++
    if (pos >= tokens.length || !exception.test(tokens[pos])) {
      throw new Error('missing exception identifier')
    }
    pos++
    return false
  }
  function atom() {
    if (pos >= tokens.length) throw new Error('missing operand')
    const token = tokens[pos++]
    if (token === '(') {
      const value = disjunction()
      if (pos >= tokens.length || tokens[pos] !== ')') throw new Error('unclosed expression')
      pos++
      return value
    }
    if (!ident.test(token) || operators.has(token)) throw new Error('invalid license operand')
    if (pos < tokens.length && tokens[pos] === 'WITH') return refusedException()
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

function markerHits(markers, text) {
  return markers.filter(([, rx]) => rx.test(text)).map(([label]) => label)
}

function forbiddenHits(policy, text) {
  return markerHits(policy.forbidden, text)
}

function permissiveHits(policy, text) {
  return markerHits(policy.permissive, text)
}

// --- build inputs ------------------------------------------------------------

// The nested package origin of a source that sits under more than one
// node_modules/ segment (node_modules/A/node_modules/B/...), or null when
// the source is directly attributed. The leftmost rule attributes such a
// source to A; the recorded origin lets the delivery prove that B is
// covered by a directly attributed package (or fail closed).
function nestedOrigin(local) {
  const segments = [...local.matchAll(PKG_SEGMENTS)]
  if (segments.length < 2) return null
  const last = segments[segments.length - 1]
  return local.slice(0, last.index + last[0].length)
}

function packageOrigins(mapFile, dashboard, asset, entry, nested) {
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
    const chain = nestedOrigin(local)
    if (chain) nested.push({ source, origin: chain })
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
  const nested = []
  const assets = emitted.map(relative => {
    const bytes = readFileSync(path.join(dist, relative))
    const twin = path.join(maps, relative)
    requireSameAsset(readFileSync(twin), bytes, relative)
    const packages = relative.endsWith('.js') ? packageOrigins(twin + '.map', dashboard, relative, manifest.get(relative), nested) : []
    return { path: relative, sha256: hash(bytes), packages }
  })
  return { assets, nested }
}

// --- notice collection -------------------------------------------------------

// Directory-independent legal identity: sorted "basename sha256" lines,
// comparable between a nested install and its delivered twin.
const legalFingerprint = entries => entries.map(([base, sha]) => `${base} ${sha}`).sort().join('\n')

// Fail-closed nested attribution: the leftmost rule attributes a source
// under node_modules/A/node_modules/B to A, which delivers only A's
// notice. That is sound only when B's name, version and legal-file hashes
// equal a directly attributed package whose notice IS delivered; a
// nested-only dependency would otherwise ship without its own notice, so
// the build fails. Mirrors dashboard_evidence._require_nested_covered.
function requireNestedCovered(dashboard, nested, packages) {
  for (const { source, origin } of nested) {
    requireThat(origin.startsWith('node_modules/'),
      `nested node_modules source outside the dashboard cannot be attributed: ${source}`)
    requireThat(!origin.split('/').includes('..'),
      `nested node_modules source escapes the dashboard tree: ${source}`)
    const dir = path.join(dashboard, origin)
    const metaFile = path.join(dir, 'package.json')
    requireThat(existsSync(metaFile),
      `nested node_modules source has no package.json: ${origin} (source ${source})`)
    const meta = json(metaFile)
    requireThat(typeof meta.name === 'string' && meta.name.length > 0
      && typeof meta.version === 'string' && meta.version.length > 0,
      `nested package without name/version: ${origin}`)
    requireThat(meta.name === origin.split('node_modules/').at(-1),
      `nested package name mismatch: ${origin}: ${meta.name}`)
    const twin = packages.find(p => p.name === meta.name)
    requireThat(twin, `nested-only dependency ${origin} (${meta.name}@${meta.version}) `
      + `is not directly attributed; source ${source} would ship without its own notice`)
    requireThat(twin.version === meta.version, `nested package ${origin} version `
      + `${meta.version} differs from the delivered ${meta.name}@${twin.version}`)
    const legal = readdirSync(dir).filter(entry => LEGAL_NAME.test(entry)
      && statSync(path.join(dir, entry)).isFile())
      .map(basename => [basename, hash(readFileSync(path.join(dir, basename)))])
    const delivered = twin.notices.map(n => [path.basename(n.origin), n.sha256])
    requireThat(legalFingerprint(legal) === legalFingerprint(delivered),
      `nested package ${origin} legal files differ from the delivered ${meta.name} notices`)
  }
}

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
  let permissive = 0
  const notices = legal.map(basename => {
    const relative = `${origin}/${basename}`
    const bytes = readFileSync(path.join(dashboard, relative))
    requireThat(bytes.toString().trim(), `empty legal file: ${relative}`)
    const hits = forbiddenHits(policy, bytes.toString())
    requireThat(hits.length === 0,
      `forbidden licence marker (${hits.join(', ')}) in ${relative} `
      + `(${policy.source})`)
    // At least one recognised permissive grant across the package's
    // delivered texts: a NOTICE-only package with a permissive lockfile
    // field must not pass on metadata alone.
    permissive += permissiveHits(policy, bytes.toString()).length
    // Delivered byte-identically under its own package name; the delivery
    // manifest binds this path's sha256 to the recorded legal bytes.
    const destination = ['packages', name, basename].join('/')
    copies.set(destination, bytes)
    return { origin: relative, path: destination, sha256: hash(bytes) }
  })
  requireThat(permissive > 0, `no recognised permissive licence marker in the `
    + `legal text of ${origin} (${policy.source})`)
  return { name, version, origin, license, notices }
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
  const { assets, nested } = emittedAssets(dashboard, dist, maps)
  const origins = [...new Set(assets.flatMap(asset => asset.packages))].sort()
  requireThat(origins.includes('node_modules/lucide-react'), 'missing Lucide source contribution')
  const copies = new Map()
  const lock = json(path.join(dashboard, 'package-lock.json')).packages
  const packages = origins.map(origin => packageNotices(policy, dashboard, lock, origin, copies))
  requireNestedCovered(dashboard, nested, packages)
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

export { LEGAL_NAME, PKG_IN_SOURCE, forbiddenHits, loadPolicy, permissiveHits, spdxAllowed }

if (process.argv[1] && import.meta.url === new URL(`file://${process.argv[1]}`).href) {
  main()
}
