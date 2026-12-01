// Copyright 2025 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

import { render } from 'preact'
import { App } from './app'
import { disablePWA, isPWAEnabled, registerServiceWorker } from './utils/pwa'
import './index.css'

render(<App />, document.getElementById('app'))

// The service worker is generated during the production build and is only
// registered when the server enables the PWA feature through the config API.
if (import.meta.env.PROD) {
  if (isPWAEnabled()) {
    if (document.readyState === 'complete') {
      registerServiceWorker()
    } else {
      window.addEventListener('load', () => registerServiceWorker(), { once: true })
    }
  } else {
    disablePWA()
  }
}
