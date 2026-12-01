// Copyright 2025 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

import { getCookie } from './cookies'

// Must match the cookie set by the Go server in internal/web/pwa.go.
const PWA_COOKIE = 'flux-pwa'
const PWA_CACHE_PREFIX = 'flux-status-'
const SERVICE_WORKER_URL = '/sw.js'

/**
 * Check whether the server enabled the PWA feature for this session.
 * @returns {boolean}
 */
export function isPWAEnabled() {
  return getCookie(PWA_COOKIE) === 'enabled'
}

/**
 * Registers the service worker generated at build time. The worker makes the
 * Web UI installable as a PWA and keeps the app shell available offline.
 *
 * A worker that takes control after the page has loaded (an update) triggers a
 * single reload so the running app picks up the new assets. The first install
 * claims the page without a reload.
 *
 * @param {ServiceWorkerContainer} [container] - Service worker container, defaults to navigator.serviceWorker.
 * @param {() => void} [reload] - Reload callback, defaults to window.location.reload.
 */
export function registerServiceWorker(
  container = typeof navigator === 'undefined' ? undefined : navigator.serviceWorker,
  reload = () => window.location.reload()
) {
  if (!container) {
    return
  }

  let hadController = Boolean(container.controller)
  let refreshing = false

  container.addEventListener('controllerchange', () => {
    if (!hadController) {
      hadController = true
      return
    }
    if (refreshing) {
      return
    }
    refreshing = true
    reload()
  })

  container.register(SERVICE_WORKER_URL, { scope: '/' }).catch((error) => {
    console.warn('Service worker registration failed:', error)
  })
}

/**
 * Removes the Flux Status service worker and its caches when the PWA feature
 * is turned off, so the UI stops being served from an old offline cache.
 *
 * @param {ServiceWorkerContainer} [container] - Service worker container, defaults to navigator.serviceWorker.
 * @param {CacheStorage} [cacheStorage] - Cache storage, defaults to globalThis.caches.
 */
export async function disablePWA(
  container = typeof navigator === 'undefined' ? undefined : navigator.serviceWorker,
  cacheStorage = globalThis.caches
) {
  if (container) {
    try {
      const registrations = await container.getRegistrations()
      const ours = registrations.filter((registration) => {
        const worker = registration.active || registration.waiting || registration.installing
        return worker?.scriptURL.endsWith(SERVICE_WORKER_URL)
      })
      await Promise.all(ours.map((registration) => registration.unregister()))
    } catch (error) {
      console.warn('Failed to unregister the service worker:', error)
    }
  }

  if (cacheStorage) {
    try {
      const keys = await cacheStorage.keys()
      await Promise.all(
        keys
          .filter((key) => key.startsWith(PWA_CACHE_PREFIX))
          .map((key) => cacheStorage.delete(key))
      )
    } catch (error) {
      console.warn('Failed to clear the PWA caches:', error)
    }
  }
}
