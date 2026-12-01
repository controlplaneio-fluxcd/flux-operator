// Copyright 2025 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

import { existsSync, readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { cwd } from 'node:process'

const webDir = cwd()
const manifest = JSON.parse(
  readFileSync(resolve(webDir, 'public/manifest.webmanifest'), 'utf8')
)
const publicDir = resolve(webDir, 'public')
const indexHtml = readFileSync(resolve(webDir, 'index.html'), 'utf8')

describe('web app manifest', () => {
  it('launches in fullscreen mode without browser chrome', () => {
    expect(manifest.display).toBe('fullscreen')
    expect(manifest.display_override[0]).toBe('fullscreen')
    expect(manifest.display_override).toContain('standalone')
    expect(manifest.start_url).toBe('/')
    expect(manifest.scope).toBe('/')
  })

  it('declares the app identity and theme', () => {
    expect(manifest.id).toBe('/')
    expect(manifest.name).toBe('Flux Status')
    expect(manifest.short_name).toBe('Flux Status')
    expect(manifest.background_color).toMatch(/^#[0-9a-f]{6}$/i)
    expect(manifest.theme_color).toMatch(/^#[0-9a-f]{6}$/i)
  })

  it('ships 192px and 512px icons for any and maskable purposes', () => {
    for (const purpose of ['any', 'maskable']) {
      const sizes = manifest.icons
        .filter((icon) => icon.purpose === purpose)
        .map((icon) => icon.sizes)

      expect(sizes).toContain('192x192')
      expect(sizes).toContain('512x512')
    }
  })

  it('references icon files that exist', () => {
    for (const icon of manifest.icons) {
      const path = resolve(publicDir, icon.src.slice(1))
      expect(existsSync(path), `${icon.src} is missing`).toBe(true)
      expect(icon.type).toBe('image/png')
    }
  })

  it('ships screenshots for the Android install prompt', () => {
    expect(manifest.screenshots.map((screenshot) => screenshot.form_factor)).toEqual([
      'narrow',
      'wide',
    ])

    for (const screenshot of manifest.screenshots) {
      const path = resolve(publicDir, screenshot.src.slice(1))
      expect(existsSync(path), `${screenshot.src} is missing`).toBe(true)
      expect(screenshot.type).toBe('image/png')
    }
  })

  it('is linked from the SPA document only when the server enables it', () => {
    expect(indexHtml).toContain('flux-pwa=enabled')
    expect(indexHtml).toContain("manifest.href = '/manifest.webmanifest'")
    expect(indexHtml).not.toContain('rel="manifest" href="/manifest.webmanifest"')
    expect(indexHtml).toContain('name="viewport" content="width=device-width, initial-scale=1.0"')
    expect(indexHtml).toContain('rel="apple-touch-icon"')
  })
})
