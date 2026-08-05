// Thin typed wrapper over window.sessionStorage. Used to avoid re-fetching
// the signal catalog (sa/1000, potentially the whole plant) and per-signal
// chart ranges (sa/1001) on every navigation within the same browser tab.
//
// sessionStorage is scoped to the tab and cleared when it closes, so this is
// a "don't repeat yourself within one visit" cache, not a persistent one —
// no explicit TTL/eviction is needed. Reads/writes are wrapped in try/catch
// because sessionStorage can throw (private browsing, quota exceeded, SSR).

const PREFIX = 'roc-monitor:'

export function cacheGet<T>(key: string): T | null {
  try {
    const raw = sessionStorage.getItem(PREFIX + key)
    return raw ? (JSON.parse(raw) as T) : null
  } catch {
    return null
  }
}

export function cacheSet<T>(key: string, value: T): void {
  try {
    sessionStorage.setItem(PREFIX + key, JSON.stringify(value))
  } catch {
    // quota exceeded or storage unavailable — silently skip caching
  }
}

export function cacheClear(key: string): void {
  try {
    sessionStorage.removeItem(PREFIX + key)
  } catch {
    // ignore
  }
}
