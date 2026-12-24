import { createApi } from './adapter'
import { WailsBridge } from './bridge'
import type { ElectronApi } from '../../../shared/types'

/**
 * Installs the Wails-backed window.api adapter before the renderer boots.
 * The app runs in the Wails WebView, where no Electron preload exposes
 * window.api, so the adapter bridges the bound Go methods instead.
 */
function installWailsApi(): void {
  if (window.api) return
  window.api = createApi(new WailsBridge()) as unknown as ElectronApi
}

installWailsApi()
