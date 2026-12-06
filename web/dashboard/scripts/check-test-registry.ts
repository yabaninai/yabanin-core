import { readdirSync, readFileSync } from 'node:fs'
import { posix } from 'node:path'

const options = new Set(['--experimental-strip-types', '--disable-warning=ExperimentalWarning'])
const specPath = /^src\/(?:[\w.-]+\/)*[\w.-]+\.test\.tsx?$/

// This is a literal registry, not a shell parser: node --test, optional known
// flags, then space-separated unquoted spec paths. No expansion or selection.
function parseTestScript(script: string): string[] {
  if (/[^\w./= -]/.test(script)) throw new Error('scripts.test contains shell syntax or unsupported characters')
  const [runner, mode, ...args] = script.split(/ +/)
  if (runner !== 'node' || mode !== '--test') throw new Error('scripts.test must start with node --test')

  while (options.has(args[0])) args.shift()
  if (!args.length) throw new Error('scripts.test needs at least one spec path')
  args.forEach(validateSpecPath)
  return args
}

function validateSpecPath(path: string): void {
  if (path.startsWith('-')) throw new Error(`Unsupported or misplaced scripts.test option: ${path}`)
  if (!specPath.test(path) || posix.normalize(path) !== path) throw new Error(`Invalid scripts.test spec path: ${path}`)
}

// Walk real directories and regular files only; do not follow symlinks.
function discoverSpecs(dir: string): string[] {
  return readdirSync(dir, { withFileTypes: true }).flatMap((entry) => {
    const path = `${dir}/${entry.name}`
    if (entry.isDirectory()) return discoverSpecs(path)
    return entry.isFile() && /\.test\.tsx?$/.test(entry.name) ? [path] : []
  })
}

function checkRegistry(listed: string[], onDisk: Set<string>): void {
  const seen = new Set<string>()
  let previous = ''
  for (const path of listed) {
    if (!onDisk.has(path)) throw new Error(`Not a regular spec file: ${path}`)
    if (seen.has(path)) throw new Error(`Duplicate scripts.test path: ${path}`)
    if (path < previous) throw new Error(`Unsorted scripts.test: ${path} must precede ${previous}`)
    seen.add(path)
    previous = path
  }
  for (const path of onDisk) {
    if (!seen.has(path)) throw new Error(`Spec missing from scripts.test: ${path}`)
  }
}

try {
  const pkg = JSON.parse(readFileSync('package.json', 'utf8'))
  checkRegistry(parseTestScript(pkg.scripts.test), new Set(discoverSpecs('src')))
} catch (error) {
  console.error(error instanceof Error ? error.message : error)
  process.exitCode = 1
}
