// Copies api/openapi.yaml to web-v2/public/openapi.yaml. The dashboard serves
// the file at /openapi.yaml, and orval writes the typed hooks from it.
//
// package.json runs this before dev, build and gen, so the copy is always
// current. It is not committed. Do not use a symlink, because some systems
// cannot keep one.
import { copyFileSync, mkdirSync } from 'node:fs'
import { dirname, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

const here = dirname(fileURLToPath(import.meta.url))
const src = resolve(here, '../../api/openapi.yaml')
const dest = resolve(here, '../public/openapi.yaml')

mkdirSync(dirname(dest), { recursive: true })
copyFileSync(src, dest)
console.log(`copied ${src} → ${dest}`)
