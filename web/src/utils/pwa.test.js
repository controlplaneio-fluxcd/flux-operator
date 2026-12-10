// Copyright 2025 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

import { disablePWA, isPWAEnabled, registerServiceWorker } from './pwa'

function fakeContainer(controller = null) {
  const listeners = new Map()

  return {
    controller,
    addEventListener: vi.fn((type, listener) => {
      const handlers = listeners.get(type) || []
      handlers.push(listener)
      listeners.set(type, handlers)
    }),
    register: vi.fn(() => Promise.resolve()),
    emit(type) {
      for (const handler of listeners.get(type) || []) {
        handler()
      }
    },
  }
}

function fakeRegistration(scriptURL) {
  return {
    active: scriptURL ? { scriptURL } : null,
    waiting: null,
    installing: null,
    unregister: vi.fn(() => Promise.resolve(true)),
  }
}

describe('registerServiceWorker', () => {
  it('does nothing when the browser has no service worker support', () => {
    expect(() => registerServiceWorker(null)).not.toThrow()
  })

  it('registers the worker at the root scope', () => {
    const container = fakeContainer()

    registerServiceWorker(container, vi.fn())

    expect(container.register).toHaveBeenCalledWith('/sw.js', { scope: '/' })
  })

  it('does not reload on the first install', () => {
    const container = fakeContainer(null)
    const reload = vi.fn()

    registerServiceWorker(container, reload)
    container.emit('controllerchange')

    expect(reload).not.toHaveBeenCalled()
  })

  it('reloads once when an update takes control', () => {
    const container = fakeContainer({})
    const reload = vi.fn()

    registerServiceWorker(container, reload)
    container.emit('controllerchange')
    container.emit('controllerchange')

    expect(reload).toHaveBeenCalledTimes(1)
  })

  it('reloads when a controller appears after the first install', () => {
    const container = fakeContainer(null)
    const reload = vi.fn()

    registerServiceWorker(container, reload)
    container.emit('controllerchange')
    container.emit('controllerchange')

    expect(reload).toHaveBeenCalledTimes(1)
  })

  it('warns when registration fails', async () => {
    const container = fakeContainer()
    container.register.mockRejectedValueOnce(new Error('boom'))
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {})

    registerServiceWorker(container, vi.fn())
    await vi.waitFor(() => {
      expect(warn).toHaveBeenCalledWith('Service worker registration failed:', expect.any(Error))
    })

    warn.mockRestore()
  })
})

describe('isPWAEnabled', () => {
  afterEach(() => {
    document.cookie = 'flux-pwa=; Max-Age=0; path=/'
  })

  it('returns true when the server enables the PWA', () => {
    document.cookie = 'flux-pwa=enabled; path=/'

    expect(isPWAEnabled()).toBe(true)
  })

  it('returns false when the server disables the PWA', () => {
    document.cookie = 'flux-pwa=disabled; path=/'

    expect(isPWAEnabled()).toBe(false)
  })

  it('returns false when the cookie is absent', () => {
    expect(isPWAEnabled()).toBe(false)
  })
})

describe('disablePWA', () => {
  it('unregisters the Flux Status worker and clears its caches', async () => {
    const ours = fakeRegistration('https://status.example.com/sw.js')
    const other = fakeRegistration('https://status.example.com/other-sw.js')
    const container = {
      getRegistrations: vi.fn(() => Promise.resolve([ours, other])),
    }
    const cacheStorage = {
      keys: vi.fn(() => Promise.resolve(['flux-status-abc', 'other-cache'])),
      delete: vi.fn(() => Promise.resolve(true)),
    }

    await disablePWA(container, cacheStorage)

    expect(ours.unregister).toHaveBeenCalledTimes(1)
    expect(other.unregister).not.toHaveBeenCalled()
    expect(cacheStorage.delete).toHaveBeenCalledWith('flux-status-abc')
    expect(cacheStorage.delete).not.toHaveBeenCalledWith('other-cache')
  })

  it('does nothing without a service worker container or cache storage', async () => {
    await expect(disablePWA(null, null)).resolves.toBeUndefined()
  })
})
