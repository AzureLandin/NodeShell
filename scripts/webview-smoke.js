/* Opt-in Wails WebView smoke probe, injected as an external same-origin script by webview-smoke.py.
 * Checks visible React shell, AppGetVersion, visible settings dialog, isolated SettingsSet marker, quits. */
/* eslint-disable @typescript-eslint/explicit-function-return-type */
;(() => {
  'use strict'
  const DEADLINE = Date.now() + 20000
  const sleep = (ms) => new Promise((resolve) => window.setTimeout(resolve, ms))
  const smoke = document.documentElement.dataset
  const mark = (stage) => (smoke.webviewSmoke = stage)
  function shown(el) {
    if (!el?.isConnected) return false
    const s = getComputedStyle(el),
      r = el.getBoundingClientRect()
    const hidden = s.display === 'none' || s.visibility === 'hidden' || s.visibility === 'collapse'
    return !hidden && Number(s.opacity) !== 0 && r.width > 0 && r.height > 0
  }
  function inView(el) {
    if (!shown(el)) return false
    const r = el.getBoundingClientRect()
    return r.right > 0 && r.bottom > 0 && r.left < innerWidth && r.top < innerHeight
  }
  async function waitFor(what, check) {
    for (;;) {
      const v = await Promise.resolve()
        .then(check)
        .catch(() => null)
      if (v) return v
      if (Date.now() >= DEADLINE) throw new Error('timed out waiting for ' + what)
      await sleep(50)
    }
  }
  function findShell() {
    if (document.readyState === 'loading' || innerWidth <= 0 || innerHeight <= 0) return null
    const app = document.querySelector('#root .app')
    const rail = app?.querySelector('nav.icon-rail')
    const sidebar = app?.querySelector('aside.sidebar')
    return inView(app) && inView(rail) && inView(sidebar) ? { rail } : null
  }
  function findSettingsButton(rail) {
    for (const b of rail.querySelectorAll('button')) {
      const label = b.getAttribute('aria-label') || b.getAttribute('title') || ''
      const gear = b.querySelector('svg[data-icon="gear"]')
      if ((gear || label === '设置' || label === 'Settings') && inView(b)) return b
    }
    return null
  }
  function findSettingsDialog() {
    for (const d of document.querySelectorAll('[role="dialog"][aria-modal="true"]')) {
      const h = document.getElementById('settings-modal-title')
      const settings = d.getAttribute('aria-labelledby') === 'settings-modal-title'
      if (settings && inView(d) && shown(h) && (h.textContent || '').trim()) return d
    }
    return null
  }
  async function run() {
    mark('waiting-shell')
    const shell = await waitFor('visible React shell', findShell)
    const app = await waitFor('AppGetVersion IPC binding', () => {
      const b = window.go?.app?.App
      return typeof b?.AppGetVersion === 'function' && typeof b?.SettingsSet === 'function' && b
    })
    const runtime = await waitFor('runtime.Quit', () => {
      return typeof window.runtime?.Quit === 'function' ? window.runtime : null
    })
    mark('checking-version')
    const version = await app.AppGetVersion()
    if (typeof version !== 'string' || !/^\d+\.\d+\.\d+(?:[-+][0-9A-Za-z.-]+)?$/.test(version)) {
      throw new Error('bad AppGetVersion')
    }
    mark('opening-settings')
    const button = await waitFor('settings button', () => findSettingsButton(shell.rail))
    button.click()
    await waitFor('visible settings dialog', findSettingsDialog)
    mark('writing-marker')
    const saved = await app.SettingsSet({ terminalFontSize: 19 })
    if (!saved || saved.terminalFontSize !== 19)
      throw new Error('SettingsSet did not persist marker')
    mark('passed')
    await sleep(0)
    runtime.Quit()
  }
  function start() {
    run().catch((e) => {
      mark('failed')
      console.error('[webview-smoke] failed:', e)
    })
  }
  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', start, { once: true })
  } else start()
})()
