export type NavSection = 'files' | 'trash' | 'activity'
export type SettingsTab = 'drives' | 'routing' | 'sync' | 'oauth' | 'tailscale'

export interface RouteState {
  section: NavSection
  folderId: string
  accountId: string
  kind: string
  q: string
  previewId: string
  settingsTab: SettingsTab | null
}

const validSettingsTabs = new Set<SettingsTab>(['drives', 'routing', 'sync', 'oauth', 'tailscale'])

export function parseLocation(loc: Pick<Location, 'pathname' | 'search'> = window.location): RouteState {
  const cleanPath = loc.pathname.replace(/\/+$/, '') || '/'
  let section: NavSection = 'files'
  let folderId = ''

  if (cleanPath === '/trash') {
    section = 'trash'
  } else if (cleanPath === '/activity') {
    section = 'activity'
  } else if (cleanPath.startsWith('/folders/')) {
    section = 'files'
    const rawId = cleanPath.slice('/folders/'.length).split('/')[0] || ''
    try {
      folderId = decodeURIComponent(rawId)
    } catch {
      folderId = rawId
    }
  }

  const params = new URLSearchParams(loc.search)
  const rawSettings = params.get('settings') as SettingsTab | null
  const settingsTab = rawSettings && validSettingsTabs.has(rawSettings) ? rawSettings : null

  return {
    section,
    folderId: section === 'files' ? folderId : '',
    accountId: params.get('account') || '',
    kind: params.get('kind') || '',
    q: params.get('q') || '',
    previewId: params.get('preview') || '',
    settingsTab,
  }
}

export function buildURL(state: RouteState): string {
  let basePath = '/files'
  if (state.section === 'trash') {
    basePath = '/trash'
  } else if (state.section === 'activity') {
    basePath = '/activity'
  } else if (state.folderId) {
    basePath = `/folders/${encodeURIComponent(state.folderId)}`
  }

  const params = new URLSearchParams()
  if (state.accountId) params.set('account', state.accountId)
  if (state.kind) params.set('kind', state.kind)
  if (state.q.trim()) params.set('q', state.q.trim())
  if (state.previewId) params.set('preview', state.previewId)
  if (state.settingsTab) params.set('settings', state.settingsTab)

  const qs = params.toString()
  return qs ? `${basePath}?${qs}` : basePath
}

export function folderHref(folderId: string, accountId = ''): string {
  return buildURL({
    section: 'files',
    folderId,
    accountId,
    kind: '',
    q: '',
    previewId: '',
    settingsTab: null,
  })
}

export function sectionHref(section: NavSection, accountId = ''): string {
  return buildURL({
    section,
    folderId: '',
    accountId: section === 'activity' ? '' : accountId,
    kind: '',
    q: '',
    previewId: '',
    settingsTab: null,
  })
}

export function isPlainLeftClick(e: MouseEvent): boolean {
  return e.button === 0 && !e.metaKey && !e.ctrlKey && !e.shiftKey && !e.altKey
}
