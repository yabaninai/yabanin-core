import { readdirSync, readFileSync } from 'node:fs'
import { posix } from 'node:path'

const options = new Set(['--experimental-strip-types', '--disable-warning=ExperimentalWarning'])
const specPath = /^src\/(?:[\w.-]+\/)*[\w.-]+\.test\.tsx?$/

// This is a literal registry, not a shell parser: node --test, optional known
// flags, then space-separated unquoted spec paths. No expansion or selection.
function parseTestScript(script: string, name: string): string[] {
  if (/[^\w./= -]/.test(script)) throw new Error(`scripts.${name} contains shell syntax or unsupported characters`)
  const [runner, mode, ...args] = script.split(/ +/)
  if (runner !== 'node' || mode !== '--test') throw new Error(`scripts.${name} must start with node --test`)

  while (options.has(args[0])) args.shift()
  if (!args.length) throw new Error(`scripts.${name} needs at least one spec path`)
  args.forEach((path) => validateSpecPath(path, name))
  return args
}

function validateSpecPath(path: string, name: string): void {
  if (path.startsWith('-')) throw new Error(`Unsupported or misplaced scripts.${name} option: ${path}`)
  if (!specPath.test(path) || posix.normalize(path) !== path) throw new Error(`Invalid scripts.${name} spec path: ${path}`)
}

// Walk real directories and regular files only; do not follow symlinks.
function discoverSpecs(dir: string): string[] {
  return readdirSync(dir, { withFileTypes: true }).flatMap((entry) => {
    const path = `${dir}/${entry.name}`
    if (entry.isDirectory()) return discoverSpecs(path)
    return entry.isFile() && /\.test\.tsx?$/.test(entry.name) ? [path] : []
  })
}

function checkRegistry(listed: string[], lane: string, onDisk: Set<string>): Set<string> {
  const seen = new Set<string>()
  let previous = ''
  for (const path of listed) {
    if (!onDisk.has(path)) throw new Error(lane === 'test' ? `Not a regular spec file: ${path}` : `Not a regular spec file in scripts.${lane}: ${path}`)
    if (seen.has(path)) throw new Error(`Duplicate scripts.${lane} path: ${path}`)
    if (path < previous) throw new Error(`Unsorted scripts.${lane}: ${path} must precede ${previous}`)
    seen.add(path)
    previous = path
  }
  return seen
}

function checkLanes(unit: Set<string>, browser: Set<string>, onDisk: Set<string>): void {
  for (const path of browser) {
    if (unit.has(path)) throw new Error(`Spec appears in both scripts.test and scripts.test:browser: ${path}`)
  }
  for (const path of onDisk) {
    if (!unit.has(path) && !browser.has(path)) throw new Error(`Spec missing from scripts.test: ${path}`)
  }
}

try {
  const pkg = JSON.parse(readFileSync('package.json', 'utf8'))
  const onDisk = new Set(discoverSpecs('src'))
  const unit = checkRegistry(parseTestScript(pkg.scripts.test, 'test'), 'test', onDisk)
  const browser = checkRegistry(parseTestScript(pkg.scripts['test:browser'], 'test:browser'), 'test:browser', onDisk)
  checkLanes(unit, browser, onDisk)
} catch (error) {
  console.error(error instanceof Error ? error.message : error)
  process.exitCode = 1
}
