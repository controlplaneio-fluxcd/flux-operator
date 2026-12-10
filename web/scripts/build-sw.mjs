// Copyright 2025 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

/*
 * Generates dist/sw.js from scripts/service-worker.js after the Vite build.
 *
 * The precache list is derived from the emitted dist directory so every hashed
 * asset is available offline. The cache version is a content hash of the same
 * files, which makes the browser install a new service worker whenever any
 * shell file changes, even when the file names stay the same.
 */

import { createHash } from 'node:crypto'
import { access, readFile, readdir, stat, writeFile } from 'node:fs/promises'
import { dirname, join, relative, sep } from 'node:path'
import { fileURLToPath } from 'node:url'

const scriptDir = dirname(fileURLToPath(import.meta.url))
const webDir = join(scriptDir, '..')
const distDir = join(webDir, 'dist')
const templatePath = join(scriptDir, 'service-worker.js')

const REQUIRED_FILES = ['index.html', 'manifest.webmanifest', 'offline.html']

// Files that must not be precached: the worker itself, source maps,
// screenshots used only by the install prompt, and the manifest, which is
// rendered dynamically from the Web UI configuration.
const isExcluded = (file) =>
  file === 'sw.js' ||
  file === 'manifest.webmanifest' ||
  file.endsWith('.map') ||
  file.startsWith('screenshots/')

async function walk(dir) {
  const entries = await readdir(dir, { withFileTypes: true })
  const files = []

  for (const entry of entries) {
    const path = join(dir, entry.name)
    if (entry.isDirectory()) {
      files.push(...(await walk(path)))
    } else if (entry.isFile()) {
      files.push(path)
    }
  }

  return files
}

async function main() {
  for (const file of REQUIRED_FILES) {
    await access(join(distDir, file))
  }

  const files = (await walk(distDir))
    .map((file) => ({ file, path: relative(distDir, file).split(sep).join('/') }))
    .filter(({ path }) => !isExcluded(path))
    .sort((a, b) => a.path.localeCompare(b.path))

  const template = await readFile(templatePath, 'utf8')

  if (!template.includes('__CACHE_VERSION__') || !template.includes('__PRECACHE_MANIFEST__')) {
    throw new Error('service-worker.js is missing the build placeholders')
  }

  const hash = createHash('sha256')
  const urls = []

  // Include the worker source so a change to the caching logic also produces a
  // new cache name and retires the previous cache.
  hash.update(template)

  for (const { file, path } of files) {
    urls.push(`/${path}`)
    hash.update(path)
    hash.update(await readFile(file))
  }

  const version = hash.digest('hex').slice(0, 16)

  const output = template
    .replace('__CACHE_VERSION__', version)
    .replace('__PRECACHE_MANIFEST__', JSON.stringify(urls, null, 2))

  const swPath = join(distDir, 'sw.js')
  await writeFile(swPath, output)

  const size = (await stat(swPath)).size
  console.log(`Generated sw.js (${version}, ${urls.length} files, ${size} bytes)`)
}

main().catch((error) => {
  console.error('Failed to generate the service worker:', error)
  process.exitCode = 1
})
