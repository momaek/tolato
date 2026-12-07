// Locale lint. Fails CI when:
//   1. en and zh-CN don't have exactly the same keys,
//   2. a message's {placeholders} differ between the two locales,
//   3. source code calls t('some.key') / $t('some.key') with a key en doesn't define.
// Run: node --experimental-strip-types scripts/check-i18n.mjs   (from web/)
import { readFileSync, readdirSync, statSync } from 'node:fs'
import { join, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'

const root = join(dirname(fileURLToPath(import.meta.url)), '..')
const { default: en } = await import(join(root, 'src/i18n/en.ts'))
const { default: zh } = await import(join(root, 'src/i18n/zh-CN.ts'))

function flatten(obj, prefix = '', out = new Map()) {
  for (const [k, v] of Object.entries(obj)) {
    const key = prefix ? `${prefix}.${k}` : k
    if (v && typeof v === 'object') flatten(v, key, out)
    else out.set(key, String(v))
  }
  return out
}

const placeholders = (s) => [...s.matchAll(/\{(\w+)\}/g)].map((m) => m[1]).sort().join(',')

const enMap = flatten(en)
const zhMap = flatten(zh)
const errors = []

for (const k of enMap.keys()) if (!zhMap.has(k)) errors.push(`zh-CN is missing ${k}`)
for (const k of zhMap.keys()) if (!enMap.has(k)) errors.push(`en is missing ${k}`)
for (const [k, v] of enMap) {
  if (zhMap.has(k) && placeholders(v) !== placeholders(zhMap.get(k))) {
    errors.push(`${k}: placeholders differ (en {${placeholders(v)}} vs zh-CN {${placeholders(zhMap.get(k))}})`)
  }
}

// Literal keys only; dynamic keys (t(`x.${y}`)) can't be checked statically.
const groups = new Set([...enMap.keys()].map((k) => k.split('.').slice(0, -1).join('.')))
function walk(dir) {
  for (const name of readdirSync(dir)) {
    const p = join(dir, name)
    if (statSync(p).isDirectory()) walk(p)
    else if (/\.(vue|ts)$/.test(name) && !p.includes('/i18n/')) {
      const src = readFileSync(p, 'utf8')
      for (const m of src.matchAll(/\$?\bt\(\s*['"]([\w.-]+)['"]/g)) {
        const key = m[1]
        // A literal that names a whole subtree is a lookup of a group, not a message.
        if (!enMap.has(key) && !groups.has(key) && key.includes('.')) {
          errors.push(`${p.slice(root.length + 1)}: t('${key}') is not defined in en.ts`)
        }
      }
    }
  }
}
walk(join(root, 'src'))

if (errors.length) {
  console.error(errors.join('\n'))
  console.error(`\n${errors.length} i18n problem(s)`)
  process.exit(1)
}
console.log(`i18n ok: ${enMap.size} keys in both locales`)
