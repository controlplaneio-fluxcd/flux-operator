// Copyright 2025 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

/*
 * Flux Status service worker.
 *
 * This file is a template. The build step in scripts/build-sw.mjs fills in the
 * content-hashed cache name and the precache manifest, then writes the result
 * to dist/sw.js. It keeps the app installable on Android and other platforms,
 * starts the UI from the cache when the server is unreachable, and never
 * caches API responses, authentication redirects or non-GET requests.
 */

const CACHE_PREFIX = 'flux-status-'
const CACHE_VERSION = '__CACHE_VERSION__'
const CACHE_NAME = CACHE_PREFIX + CACHE_VERSION
const PRECACHE_URLS = __PRECACHE_MANIFEST__

const INDEX_URL = '/index.html'
const OFFLINE_URL = '/offline.html'
const PRECACHED = new Set(PRECACHE_URLS)
const BYPASS_PREFIXES = ['/api/', '/oauth2/', '/logout']
// The manifest is rendered by the server from the live configuration, so it
// must always be fetched from the network instead of a stale offline cache.
const BYPASS_PATHS = new Set(['/manifest.webmanifest'])

const isBypassed = (pathname) =>
  BYPASS_PREFIXES.some((prefix) =>
    prefix.endsWith('/') ? pathname.startsWith(prefix) : pathname === prefix
  )

const isCacheableAsset = (pathname) =>
  PRECACHED.has(pathname) ||
  pathname.startsWith('/assets/') ||
  pathname.startsWith('/fonts/') ||
  pathname.startsWith('/icons/')

// Install: precache the current build. The install fails if any file cannot be
// fetched, which keeps the previous worker and its complete cache in control
// instead of activating a partially populated cache.
self.addEventListener('install', (event) => {
  event.waitUntil(
    (async () => {
      const cache = await caches.open(CACHE_NAME)
      await Promise.all(
        PRECACHE_URLS.map((url) => cache.add(new Request(url, { cache: 'reload' })))
      )
      await self.skipWaiting()
    })()
  )
})

// Activate: drop caches from older builds and take control of open clients so
// the next navigation is served by this version.
self.addEventListener('activate', (event) => {
  event.waitUntil(
    (async () => {
      const keys = await caches.keys()
      await Promise.all(
        keys
          .filter((key) => key.startsWith(CACHE_PREFIX) && key !== CACHE_NAME)
          .map((key) => caches.delete(key))
      )
      await self.clients.claim()
    })()
  )
})

async function cacheFirst(request) {
  const cached = await caches.match(request)
  if (cached) {
    return cached
  }

  const response = await fetch(request)
  if (response.ok) {
    const cache = await caches.open(CACHE_NAME)
    await cache.put(request, response.clone())
  }
  return response
}

// Navigations prefer the network so a new deployment is picked up immediately.
// If the network is unavailable, serve the last index.html from the cache so
// the installed app can still open, with the offline page as a last resort.
async function networkFirstNavigation(request) {
  try {
    const response = await fetch(request)
    if (response.ok) {
      const cache = await caches.open(CACHE_NAME)
      await cache.put(INDEX_URL, response.clone())
    }
    return response
  } catch {
    return (
      (await caches.match(INDEX_URL)) ||
      (await caches.match(OFFLINE_URL)) ||
      new Response('Offline', {
        status: 503,
        headers: { 'Content-Type': 'text/plain; charset=utf-8' },
      })
    )
  }
}

self.addEventListener('fetch', (event) => {
  const { request } = event
  if (request.method !== 'GET') {
    return
  }

  const url = new URL(request.url)
  if (url.origin !== self.location.origin || BYPASS_PATHS.has(url.pathname) || isBypassed(url.pathname)) {
    return
  }

  if (request.mode === 'navigate') {
    event.respondWith(networkFirstNavigation(request))
    return
  }

  if (isCacheableAsset(url.pathname)) {
    event.respondWith(cacheFirst(request))
  }
})
