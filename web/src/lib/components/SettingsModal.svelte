<script lang="ts">
  import { onMount, untrack } from 'svelte'
  import { apiRequest, formatBytes, formatShortDate, TILE_COLORS } from '../api'
  import type {
    DriveAccount,
    MeshStatus,
    OAuthConfigView,
    RoutingPolicy,
    SystemSettingsView,
    UpdateStatusView,
  } from '../types'

  let {
    initialTab = 'drives',
    accounts,
    routingPolicy,
    tailscale,
    isAdmin = true,
    username = '',
    appVersion = '',
    onLogout,
    onTabChange,
    onClose,
    onRefreshAll,
  }: {
    initialTab?: 'drives' | 'routing' | 'sync' | 'oauth' | 'tailscale'
    accounts: DriveAccount[]
    routingPolicy: RoutingPolicy
    tailscale: MeshStatus
    isAdmin?: boolean
    username?: string
    appVersion?: string
    onLogout?: () => void
    onTabChange?: (tab: 'drives' | 'routing' | 'sync' | 'oauth' | 'tailscale') => void
    onClose: () => void
    onRefreshAll: () => Promise<void>
  } = $props()

  let activeTab = $state<'drives' | 'routing' | 'sync'>('drives')
  let notice = $state('')
  let errMsg = $state('')
  let busy = $state(false)

  // System Auto-Sync & Background Auto-Update state
  let sysLoaded = $state(false)
  let autoSyncEnabled = $state(true)
  let autoSyncIntervalMin = $state(60)
  let autoUpdateEnabled = $state(true)
  let lastAutoSyncAt = $state<string | undefined>(undefined)
  let nextAutoSyncAt = $state<string | undefined>(undefined)
  let updateStatus = $state<UpdateStatusView>({
    currentVersion: 'dev',
    updateAvailable: false,
    isDevBuild: true,
    checking: false,
    updating: false,
  })
  let updateWatchActive = $state(false)
  let isAndroidApp = $derived(
    Boolean(
      updateStatus.isAndroidApk ||
        (typeof window !== 'undefined' && (window as any).TesseraAndroid?.isAndroidApp?.())
    )
  )

  const SYNC_INTERVAL_OPTIONS = [
    { value: 15, label: 'Every 15 minutes' },
    { value: 30, label: 'Every 30 minutes' },
    { value: 60, label: 'Every hour (Recommended)' },
    { value: 180, label: 'Every 3 hours' },
    { value: 360, label: 'Every 6 hours' },
    { value: 720, label: 'Every 12 hours' },
    { value: 1440, label: 'Once a day' },
  ]

  // Advanced / OAuth state (hidden inside disclosure unless unconfigured)
  let oauthLoaded = $state(false)
  let oauthConfigured = $state(true)
  let hasBuiltinOAuth = $state(true)
  let usingBuiltinOAuth = $state(true)
  let hasClientSecret = $state(false)
  let clientId = $state('')
  let clientSecret = $state('')
  let redirectUri = $state('')
  let scopeMode = $state<'drive_metadata' | 'drive_file' | 'drive_full'>('drive_metadata')

  let showManualCallback = $state(false)
  let manualCallbackUrl = $state('')
  let advancedOpen = $state(false)

  let tailscaleEndpoint = $derived.by(() => {
    if (!tailscale.detected) return ''
    const lastColon = tailscale.listenAddr.lastIndexOf(':')
    const port = lastColon >= 0 ? tailscale.listenAddr.slice(lastColon + 1) || '8480' : '8480'
    if (tailscale.ipv4 && tailscale.ipv4.length > 0) {
      return `http://${tailscale.ipv4[0]}:${port}`
    }
    if (tailscale.ipv6 && tailscale.ipv6.length > 0) {
      return `http://[${tailscale.ipv6[0]}]:${port}`
    }
    return ''
  })

  // Account nickname/color edit state
  let editingAccountId = $state<string | null>(null)
  let editAlias = $state('')
  let editColor = $state('#E06D53')

  // Routing form state
  let routeMode = $state<RoutingPolicy['mode']>('most_available')
  let orderedIds = $state<string[]>([])

  $effect(() => {
    if (initialTab === 'routing') activeTab = 'routing'
    else if (initialTab === 'oauth' || initialTab === 'tailscale') {
      activeTab = 'routing'
      advancedOpen = true
    } else if (initialTab === 'sync') activeTab = 'sync'
    else activeTab = 'drives'
  })

  $effect(() => {
    routeMode = routingPolicy.mode
  })

  $effect(() => {
    const currentSet = new Set(accounts.map((a) => a.id))
    const kept = orderedIds.filter((id) => currentSet.has(id))
    const missing = accounts.map((a) => a.id).filter((id) => !kept.includes(id))
    if (kept.length !== orderedIds.length || missing.length > 0) {
      orderedIds = [...kept, ...missing]
    }
  })

  function selectTab(tab: 'drives' | 'routing' | 'sync') {
    activeTab = tab
    onTabChange?.(tab)
  }

  function applySystemPayload(res: { settings?: SystemSettingsView; update?: UpdateStatusView }) {
    if (res.settings) {
      autoSyncEnabled = res.settings.autoSyncEnabled
      autoSyncIntervalMin = res.settings.autoSyncIntervalMinutes || 60
      autoUpdateEnabled = res.settings.autoUpdateEnabled
      lastAutoSyncAt = res.settings.lastAutoSyncAt
      nextAutoSyncAt = res.settings.nextAutoSyncAt
      sysLoaded = true
    }
    if (res.update) {
      updateStatus = res.update
      if (res.update.updating) {
        updateWatchActive = true
      }
    }
  }

  async function loadSystemSettings(signal?: AbortSignal) {
    try {
      const res = await apiRequest<{ settings: SystemSettingsView; update: UpdateStatusView }>(
        '/api/system/settings',
        { signal }
      )
      if (!signal?.aborted) {
        applySystemPayload(res)
      }
    } catch {
      // ignore initial load error
    }
  }

  async function saveSystemPrefs(nextSyncEn: boolean, nextIntervalMin: number, nextUpdateEn: boolean) {
    autoSyncEnabled = nextSyncEn
    autoSyncIntervalMin = nextIntervalMin
    autoUpdateEnabled = nextUpdateEn
    busy = true
    errMsg = ''
    try {
      const res = await apiRequest<{ settings: SystemSettingsView; update: UpdateStatusView }>(
        '/api/system/settings',
        {
          method: 'PUT',
          body: JSON.stringify({
            autoSyncEnabled: nextSyncEn,
            autoSyncIntervalMinutes: nextIntervalMin,
            autoUpdateEnabled: nextUpdateEn,
          }),
        }
      )
      applySystemPayload(res)
      flashNotice('Saved sync & update settings.')
    } catch (err: any) {
      errMsg = err.message
    } finally {
      busy = false
    }
  }

  async function checkUpdatesNow() {
    busy = true
    errMsg = ''
    try {
      const res = await apiRequest<{ settings?: SystemSettingsView; update: UpdateStatusView }>(
        '/api/system/update/check',
        { method: 'POST' }
      )
      applySystemPayload(res)
      if (res.update.updateAvailable) {
        if (autoUpdateEnabled && !isAndroidApp) {
          updateWatchActive = true
          flashNotice(`Found ${res.update.latestVersion} — installing in background…`)
        } else {
          flashNotice(`New release ${res.update.latestVersion} is available!`)
        }
      } else {
        flashNotice('You are running the latest version.')
      }
    } catch (err: any) {
      errMsg = err.message
    } finally {
      busy = false
    }
  }

  async function installUpdateNow() {
    const bridge = typeof window !== 'undefined' ? (window as any).TesseraAndroid : undefined
    if (bridge?.triggerApkUpdate) {
      errMsg = ''
      updateWatchActive = true
      flashNotice('Downloading & verifying signed APK from GitHub Releases…')
      bridge.triggerApkUpdate()
      return
    }
    if (isAndroidApp && updateStatus.apkDownloadUrl) {
      window.open(updateStatus.apkDownloadUrl, '_blank', 'noopener')
      return
    }
    busy = true
    errMsg = ''
    try {
      const res = await apiRequest<{ update: UpdateStatusView }>('/api/system/update/apply', {
        method: 'POST',
      })
      if (res.update) updateStatus = res.update
      updateWatchActive = true
    } catch (err: any) {
      errMsg = err.message
    } finally {
      busy = false
    }
  }

  $effect(() => {
    if (!updateWatchActive) return

    const baselineVersion = untrack(() => updateStatus.currentVersion)
    let active = true
    let polling = false
    let ticks = 0
    let reloadTimeout: ReturnType<typeof setTimeout> | null = null

    const timer = setInterval(async () => {
      if (!active || polling) return
      polling = true
      ticks++
      if (ticks > 90) {
        clearInterval(timer)
        updateWatchActive = false
        polling = false
        return
      }
      try {
        const health = await apiRequest<{ status: string; version?: string }>('/api/health')
        if (!active) return
        if (health.version && health.version !== baselineVersion) {
          clearInterval(timer)
          flashNotice(`Updated to ${health.version}! Reloading…`)
          reloadTimeout = setTimeout(() => window.location.reload(), 700)
          return
        }
        const res = await apiRequest<{ settings: SystemSettingsView; update: UpdateStatusView }>(
          '/api/system/settings'
        )
        if (!active) return
        applySystemPayload(res)
        if (!res.update.updating) {
          clearInterval(timer)
          updateWatchActive = false
          if (res.update.lastError) {
            errMsg = res.update.lastError
          }
        }
      } catch {
        // Server may be mid-restart via syscall.Exec; keep polling until it comes right back
      } finally {
        polling = false
      }
    }, 1200)

    return () => {
      active = false
      clearInterval(timer)
      if (reloadTimeout) clearTimeout(reloadTimeout)
    }
  })

  function formatRelativeCountdown(iso?: string): string {
    if (!iso) return ''
    const diffMs = new Date(iso).getTime() - Date.now()
    if (!Number.isFinite(diffMs)) return ''
    if (diffMs <= 60_000) return 'in less than a minute'
    const mins = Math.round(diffMs / 60_000)
    if (mins < 60) return `in ${mins} min`
    const hrs = Math.floor(mins / 60)
    const rem = mins % 60
    return rem > 0 ? `in ${hrs}h ${rem}m` : `in ${hrs} ${hrs === 1 ? 'hour' : 'hours'}`
  }

  onMount(() => {
    const ctrl = new AbortController()
    void loadSystemSettings(ctrl.signal)

    if (typeof window !== 'undefined') {
      ;(window as any).__tesseraOnApkUpdateResult = (ok: boolean, msg: string) => {
        updateWatchActive = false
        if (ok) {
          flashNotice(msg || 'Opening Android system updater…')
        } else if (msg) {
          errMsg = msg
        }
      }
    }

    apiRequest<OAuthConfigView>('/api/oauth/config', { signal: ctrl.signal })
      .then((cfg) => {
        if (ctrl.signal.aborted) return
        oauthConfigured = cfg.configured
        if (!cfg.configured) {
          advancedOpen = true
        }
        hasBuiltinOAuth = Boolean(cfg.hasBuiltin)
        usingBuiltinOAuth = Boolean(cfg.usingBuiltin)
        hasClientSecret = cfg.hasClientSecret
        clientId = cfg.clientId
        redirectUri = cfg.redirectUri || cfg.defaultRedirectUri
        scopeMode = cfg.scopeMode || 'drive_metadata'
        oauthLoaded = true
      })
      .catch(() => undefined)

    return () => {
      ctrl.abort()
      if (typeof window !== 'undefined') {
        delete (window as any).__tesseraOnApkUpdateResult
      }
    }
  })

  function flashNotice(msg: string) {
    errMsg = ''
    notice = msg
    setTimeout(() => {
      if (notice === msg) notice = ''
    }, 3500)
  }

  async function startGoogleConnect() {
    busy = true
    errMsg = ''
    try {
      const res = await apiRequest<{ authUrl: string; redirectUri: string }>('/api/oauth/google/start', {
        method: 'POST',
      })
      const isRemoteHost =
        window.location.hostname !== 'localhost' &&
        window.location.hostname !== '127.0.0.1' &&
        res.redirectUri.includes('localhost')
      if (isRemoteHost) {
        showManualCallback = true
        window.open(res.authUrl, '_blank', 'noopener')
        busy = false
      } else {
        window.location.href = res.authUrl
        // On Android, MainActivity opens accounts.google.com in Chrome Custom Tabs while keeping this WebView alive
        setTimeout(() => {
          busy = false
        }, 1500)
      }
    } catch (err: any) {
      errMsg = err.message
      busy = false
    }
  }

  async function submitManualCallback(e: Event) {
    e.preventDefault()
    busy = true
    errMsg = ''
    try {
      await apiRequest('/api/oauth/google/manual-exchange', {
        method: 'POST',
        body: JSON.stringify({ callbackUrl: manualCallbackUrl }),
      })
      manualCallbackUrl = ''
      showManualCallback = false
      await onRefreshAll()
      flashNotice('Google account connected — syncing files in the background!')
    } catch (err: any) {
      errMsg = err.message
    } finally {
      busy = false
    }
  }

  function beginEditAccount(acc: DriveAccount) {
    editingAccountId = acc.id
    editAlias = acc.alias
    editColor = acc.color
  }

  async function saveAccountEdit(id: string) {
    busy = true
    errMsg = ''
    try {
      await apiRequest(`/api/accounts/${id}`, {
        method: 'PATCH',
        body: JSON.stringify({ alias: editAlias, color: editColor }),
      })
      editingAccountId = null
      await onRefreshAll()
      flashNotice('Saved label.')
    } catch (err: any) {
      errMsg = err.message
    } finally {
      busy = false
    }
  }

  async function syncSingleAccount(id: string) {
    busy = true
    errMsg = ''
    try {
      await apiRequest(`/api/accounts/${id}/sync`, { method: 'POST' })
      await onRefreshAll()
      flashNotice('Syncing files from Google Drive in the background…')
    } catch (err: any) {
      errMsg = err.message
    } finally {
      busy = false
    }
  }

  async function disconnectAccount(acc: DriveAccount) {
    if (!confirm(`Remove ${acc.email} from this app? Your files in Google Drive will NOT be deleted.`)) {
      return
    }
    busy = true
    errMsg = ''
    try {
      await apiRequest(`/api/accounts/${acc.id}`, { method: 'DELETE' })
      await onRefreshAll()
      flashNotice(`Removed ${acc.email}.`)
    } catch (err: any) {
      errMsg = err.message
    } finally {
      busy = false
    }
  }

  function movePriority(index: number, delta: number) {
    const next = [...orderedIds]
    const target = index + delta
    if (target < 0 || target >= next.length) return
    const [item] = next.splice(index, 1)
    next.splice(target, 0, item)
    orderedIds = next
  }

  async function saveRouting() {
    busy = true
    errMsg = ''
    try {
      await apiRequest('/api/routing', {
        method: 'PUT',
        body: JSON.stringify({
          mode: routeMode,
          orderedAccountIds: orderedIds,
        }),
      })
      await onRefreshAll()
      flashNotice('Upload preference saved.')
    } catch (err: any) {
      errMsg = err.message
    } finally {
      busy = false
    }
  }

  async function saveOAuth(e: Event) {
    e.preventDefault()
    busy = true
    errMsg = ''
    try {
      await apiRequest('/api/oauth/config', {
        method: 'POST',
        body: JSON.stringify({ clientId, clientSecret, redirectUri, scopeMode }),
      })
      clientSecret = ''
      oauthConfigured = true
      usingBuiltinOAuth = false
      hasClientSecret = true
      flashNotice('Saved custom Google OAuth settings.')
      await onRefreshAll()
    } catch (err: any) {
      errMsg = err.message
    } finally {
      busy = false
    }
  }

  async function resetToBuiltinOAuth() {
    busy = true
    errMsg = ''
    try {
      await apiRequest('/api/oauth/config', { method: 'DELETE' })
      clientId = ''
      clientSecret = ''
      hasClientSecret = false
      usingBuiltinOAuth = true
      oauthConfigured = true
      flashNotice('Restored default Google sign-in.')
      await onRefreshAll()
    } catch (err: any) {
      errMsg = err.message
    } finally {
      busy = false
    }
  }

  function accountById(id: string): DriveAccount | undefined {
    return accounts.find((a) => a.id === id)
  }
</script>

<!-- svelte-ignore a11y_click_events_have_key_events -->
<!-- svelte-ignore a11y_no_static_element_interactions -->
<div class="modal-backdrop" onclick={onClose}>
  <div class="modal-card" onclick={(e) => e.stopPropagation()}>
    <div class="settings-sticky-top">
      <header class="settings-header">
        <div class="header-titles">
          <h2>Settings & Accounts</h2>
          {#if username || appVersion}
            <p class="header-sub">
              {#if username}<span>{username}</span>{/if}
              {#if username && appVersion}<span> · </span>{/if}
              {#if appVersion}<span class="mono">{appVersion}</span>{/if}
            </p>
          {/if}
        </div>
        <button class="btn btn-sm btn-ghost btn-icon" onclick={onClose} aria-label="Close">✕</button>
      </header>

      <nav class="tab-bar">
        <button class:active={activeTab === 'drives'} onclick={() => selectTab('drives')}>
          Accounts ({accounts.length})
        </button>
        <button class:active={activeTab === 'routing'} onclick={() => selectTab('routing')}>
          Upload Settings
        </button>
        <button class:active={activeTab === 'sync'} onclick={() => selectTab('sync')}>
          {isAdmin ? 'Sync & Updates' : 'Auto-Sync'}
          {#if isAdmin && updateStatus.updateAvailable}
            <span class="upd-dot" title="Update available"></span>
          {/if}
        </button>
      </nav>
    </div>

    <div class="settings-body">
      {#if notice}
        <div class="banner ok">{notice}</div>
      {/if}
      {#if errMsg}
        <div class="banner err">{errMsg}</div>
      {/if}

      {#if activeTab === 'drives'}
        <div class="top-add-row">
          <p class="subtext">Add your Google accounts to view all their folders and files together.</p>
          <button class="btn btn-primary" onclick={startGoogleConnect} disabled={busy}>
            + Add Google Account
          </button>
        </div>

        {#if showManualCallback}
          <form class="remote-helper" onsubmit={submitManualCallback}>
            <strong>Finish signing in from this device</strong>
            <p>
              After clicking Allow on Google in the other tab, copy the address bar link starting with <code>http://localhost</code> and paste it below:
            </p>
            <div class="inline-row">
              <input
                class="input"
                placeholder="Paste link here…"
                bind:value={manualCallbackUrl}
                required
              />
              <button class="btn btn-primary" type="submit" disabled={busy}>Finish</button>
            </div>
          </form>
        {/if}

        <div class="account-list">
          {#if accounts.length === 0}
            <div class="empty-box">
              Tap <strong>+ Add Google Account</strong> above to connect your first Google Drive.
            </div>
          {:else}
            {#each accounts as acc (acc.id)}
              {@const pct = acc.totalBytes && acc.totalBytes > 0 ? Math.min(100, Math.round((acc.usedBytes / acc.totalBytes) * 100)) : 8}
              <div class="acc-card">
                <div class="acc-top">
                  <div class="acc-identity">
                    <span class="big-swatch" style="background: {acc.color};"></span>
                    <div class="acc-texts">
                      <div class="acc-title-row">
                        <strong>{acc.email}</strong>
                        {#if acc.syncing}
                          <span class="sync-pill">
                            <span class="mini-spin" aria-hidden="true"></span>
                            Syncing
                          </span>
                        {/if}
                      </div>
                      {#if acc.alias && acc.alias !== acc.email && acc.alias !== acc.displayName}
                        <div class="acc-email">{acc.alias}</div>
                      {/if}
                      {#if acc.syncing && acc.syncStage}
                        <div class="acc-sync-stage">{acc.syncStage}</div>
                      {/if}
                    </div>
                  </div>

                  <div class="acc-buttons">
                    {#if acc.scopeMode === 'drive_file'}
                      <button class="btn btn-sm btn-primary" onclick={startGoogleConnect} disabled={busy}>
                        Reconnect
                      </button>
                    {/if}
                    <button class="btn btn-sm" onclick={() => beginEditAccount(acc)} disabled={busy}>
                      Rename
                    </button>
                    <button
                      class="btn btn-sm"
                      onclick={() => syncSingleAccount(acc.id)}
                      disabled={busy || Boolean(acc.syncing)}
                    >
                      {acc.syncing ? 'Syncing…' : 'Refresh'}
                    </button>
                    <button class="btn btn-sm btn-danger" onclick={() => disconnectAccount(acc)} disabled={busy}>
                      Remove
                    </button>
                  </div>
                </div>

                <div class="usage-wrap">
                  <div class="usage-bar">
                    <div style="width: {pct}%; background: {acc.color};"></div>
                  </div>
                  <div class="usage-label">
                    <span>{formatBytes(acc.usedBytes)} used of {acc.totalBytes ? formatBytes(acc.totalBytes) : 'Unlimited'}</span>
                    <span>{acc.managedFiles} files</span>
                  </div>
                </div>

                {#if acc.lastError}
                  <div class="acc-err">{acc.lastError}</div>
                {/if}

                {#if editingAccountId === acc.id}
                  <div class="edit-drawer">
                    <input class="input" bind:value={editAlias} placeholder="Nickname (e.g. Personal)" />
                    <div class="swatch-picker">
                      {#each TILE_COLORS as c}
                        <button
                          type="button"
                          class="color-dot"
                          class:picked={editColor.toUpperCase() === c}
                          style="background: {c};"
                          onclick={() => (editColor = c)}
                          aria-label="Pick color"
                        ></button>
                      {/each}
                    </div>
                    <div class="edit-btns">
                      <button class="btn btn-sm btn-ghost" onclick={() => (editingAccountId = null)}>Cancel</button>
                      <button class="btn btn-sm btn-primary" onclick={() => saveAccountEdit(acc.id)}>Save</button>
                    </div>
                  </div>
                {/if}
              </div>
            {/each}
          {/if}
        </div>

        {#if onLogout}
          <div class="session-footer-card">
            <div class="session-meta">
              <strong>Vault Session</strong>
              <span class="session-email">{username || 'Signed in'}</span>
            </div>
            <button type="button" class="btn btn-sm" onclick={onLogout}>Sign Out</button>
          </div>
        {/if}

      {:else if activeTab === 'sync'}
        <!-- Automatic Google Drive Sync Card -->
        <section class="pref-card">
          <div class="pref-row">
            <div class="pref-copy">
              <strong>Automatic Google Drive Sync</strong>
              <p class="subtext">
                Periodically refreshes folders, files, and free space across all connected Google accounts.
              </p>
            </div>
            <button
              type="button"
              role="switch"
              aria-checked={autoSyncEnabled}
              aria-label="Toggle automatic Google Drive sync"
              class="switch-btn"
              class:on={autoSyncEnabled}
              disabled={busy || !sysLoaded}
              onclick={() => saveSystemPrefs(!autoSyncEnabled, autoSyncIntervalMin, autoUpdateEnabled)}
            >
              <span class="switch-knob"></span>
            </button>
          </div>

          {#if autoSyncEnabled}
            <div class="pref-subrow">
              <label class="freq-label" for="sync-interval-select">Sync every</label>
              <select
                id="sync-interval-select"
                class="input freq-select"
                value={autoSyncIntervalMin}
                disabled={busy}
                onchange={(e) => {
                  const v = Number((e.currentTarget as HTMLSelectElement).value) || 60
                  void saveSystemPrefs(true, v, autoUpdateEnabled)
                }}
              >
                {#each SYNC_INTERVAL_OPTIONS as opt (opt.value)}
                  <option value={opt.value}>{opt.label}</option>
                {/each}
                {#if !SYNC_INTERVAL_OPTIONS.some((o) => o.value === autoSyncIntervalMin)}
                  <option value={autoSyncIntervalMin}>Every {autoSyncIntervalMin} minutes</option>
                {/if}
              </select>
            </div>
          {/if}

          <div class="pref-meta">
            {#if autoSyncEnabled}
              {#if nextAutoSyncAt}
                <span>Next automatic sync {formatRelativeCountdown(nextAutoSyncAt)}</span>
              {:else}
                <span>Scheduled every {autoSyncIntervalMin} minutes</span>
              {/if}
              {#if lastAutoSyncAt}
                <span>· Last auto-sync: {formatShortDate(lastAutoSyncAt)}</span>
              {/if}
            {:else}
              <span>Automatic sync is disabled. Tap <strong>↻ Refresh</strong> anytime to sync manually.</span>
            {/if}
          </div>
        </section>

        <!-- GitHub Releases Background Auto-Update Card (server administrator / local app owner) -->
        {#if isAdmin}
        <section class="pref-card">
          <div class="pref-row">
            <div class="pref-copy">
              <strong>{isAndroidApp ? 'App Updates (GitHub Releases APK)' : 'Automatic App Updates'}</strong>
              <p class="subtext">
                {isAndroidApp
                  ? 'Verifies SHA-256 checksums on new GitHub Release APKs and opens the Android system updater while keeping your local Drive data intact.'
                  : 'Checks GitHub Releases and installs checksum-verified updates automatically in the background while idle.'}
              </p>
            </div>
            {#if !isAndroidApp}
              <button
                type="button"
                role="switch"
                aria-checked={autoUpdateEnabled}
                aria-label="Toggle automatic background app updates"
                class="switch-btn"
                class:on={autoUpdateEnabled}
                disabled={busy || !sysLoaded}
                onclick={() => saveSystemPrefs(autoSyncEnabled, autoSyncIntervalMin, !autoUpdateEnabled)}
              >
                <span class="switch-knob"></span>
              </button>
            {/if}
          </div>

          <div class="version-grid">
            <div>
              <span class="ver-lbl">Current version</span>
              <strong class="mono">{updateStatus.currentVersion}</strong>
            </div>
            <div>
              <span class="ver-lbl">Latest GitHub release</span>
              <div class="ver-val-row">
                {#if updateStatus.latestVersion}
                  {#if updateStatus.releaseUrl}
                    <a
                      class="mono ver-link"
                      href={updateStatus.releaseUrl}
                      target="_blank"
                      rel="noopener noreferrer"
                    >
                      {updateStatus.latestVersion} ↗
                    </a>
                  {:else}
                    <strong class="mono">{updateStatus.latestVersion}</strong>
                  {/if}
                  {#if updateStatus.updateAvailable}
                    <span class="ver-badge avail">Update available</span>
                  {:else if !updateStatus.isDevBuild}
                    <span class="ver-badge ok">Up to date</span>
                  {/if}
                {:else}
                  <span class="muted">Not checked yet</span>
                {/if}
              </div>
            </div>
          </div>

          {#if updateStatus.updating || updateWatchActive}
            <div class="upd-progress">
              <span class="mini-spin" aria-hidden="true"></span>
              <span>{updateStatus.stage || 'Installing update & restarting in background…'}</span>
            </div>
          {/if}

          {#if updateStatus.lastError}
            <div class="acc-err">{updateStatus.lastError}</div>
          {/if}

          <div class="upd-actions">
            <span class="pref-meta">
              {#if updateStatus.lastCheckedAt}
                Last checked: {formatShortDate(updateStatus.lastCheckedAt)}
              {:else}
                Checks GitHub Releases automatically every 6 hours
              {/if}
            </span>

            <div class="upd-btns">
              <button
                class="btn btn-sm"
                onclick={checkUpdatesNow}
                disabled={busy || updateStatus.checking || updateStatus.updating}
              >
                {updateStatus.checking ? 'Checking…' : 'Check for Updates'}
              </button>

              {#if updateStatus.updateAvailable && !updateStatus.updating}
                <button class="btn btn-sm btn-primary" onclick={installUpdateNow} disabled={busy}>
                  {isAndroidApp
                    ? `Update APK (${updateStatus.latestVersion})`
                    : `Install ${updateStatus.latestVersion} Now`}
                </button>
              {/if}
            </div>
          </div>
        </section>
        {/if}

      {:else}
        <p class="subtext">When you upload new files, choose how an account is picked automatically:</p>

        <div class="mode-grid">
          <button
            type="button"
            class="mode-card"
            class:selected={routeMode === 'most_available'}
            onclick={() => (routeMode = 'most_available')}
          >
            <strong>Most Free Space (Recommended)</strong>
            <span>Saves new files to whichever Google account has the most free room left.</span>
          </button>

          <button
            type="button"
            class="mode-card"
            class:selected={routeMode === 'round_robin'}
            onclick={() => (routeMode = 'round_robin')}
          >
            <strong>Take Turns</strong>
            <span>Spreads new files evenly across your connected Google accounts.</span>
          </button>

          <button
            type="button"
            class="mode-card"
            class:selected={routeMode === 'priority'}
            onclick={() => (routeMode = 'priority')}
          >
            <strong>In Order</strong>
            <span>Fills the first account below, then moves down the list when full.</span>
          </button>
        </div>

        {#if accounts.length > 1 && routeMode === 'priority'}
          <div class="priority-section">
            <div class="field-label">Account Order</div>
            {#each orderedIds as id, idx (id)}
              {@const acc = accountById(id)}
              {#if acc}
                <div class="prio-row">
                  <span class="prio-rank">{idx + 1}.</span>
                  <span class="tile-swatch" style="background: {acc.color};"></span>
                  <strong class="prio-name">{acc.email}</strong>
                  <div class="prio-btns">
                    <button class="btn btn-sm" onclick={() => movePriority(idx, -1)} disabled={idx === 0}>↑</button>
                    <button class="btn btn-sm" onclick={() => movePriority(idx, 1)} disabled={idx === orderedIds.length - 1}>↓</button>
                  </div>
                </div>
              {/if}
            {/each}
          </div>
        {/if}

        <div class="form-footer">
          <button class="btn btn-primary" onclick={saveRouting} disabled={busy}>
            Save Preference
          </button>
        </div>

        <!-- Admin / Technical Details safely tucked out of everyday view -->
        <details class="adv-details" bind:open={advancedOpen}>
          <summary>Advanced setup & backup</summary>
          <div class="adv-body">
            <div class="adv-row">
              <div>
                <strong>Database Backup</strong>
                <p class="subtext">Download a snapshot of your isolated SQLite vault database.</p>
              </div>
              <a class="btn btn-sm" href="/api/system/backup" download>Download Backup</a>
            </div>

            <div class="adv-row">
              <div>
                <strong>Remote Access (Tailscale)</strong>
                <p class="subtext">
                  {#if tailscaleEndpoint}
                    Active on <code>{tailscaleEndpoint}</code>
                  {:else}
                    Listening on <code>{tailscale.listenAddr}</code>
                  {/if}
                </p>
              </div>
              <button class="btn btn-sm" onclick={() => { selectTab('drives'); showManualCallback = true }}>
                Paste Remote Sign-In Link
              </button>
            </div>

            {#if oauthLoaded}
              <form class="oauth-mini" onsubmit={saveOAuth}>
                <strong>Custom Google OAuth Client {usingBuiltinOAuth ? '(using built-in default)' : '(custom active)'}</strong>
                <input class="input" bind:value={clientId} placeholder="Google OAuth Client ID" required />
                <input
                  class="input"
                  type="password"
                  bind:value={clientSecret}
                  placeholder={hasClientSecret ? 'Client Secret (saved)' : 'Google OAuth Client Secret'}
                  required={!hasClientSecret}
                />
                <input class="input" bind:value={redirectUri} placeholder="Redirect URI" required />
                <div class="form-footer">
                  {#if hasBuiltinOAuth && !usingBuiltinOAuth}
                    <button class="btn btn-sm" type="button" onclick={resetToBuiltinOAuth} disabled={busy}>
                      Use Built-in Default
                    </button>
                  {/if}
                  <button class="btn btn-sm" type="submit" disabled={busy}>Save Custom Client</button>
                </div>
              </form>
            {/if}
          </div>
        </details>
      {/if}
    </div>
  </div>
</div>

<style>
  .settings-sticky-top {
    position: sticky;
    top: 0;
    z-index: 6;
    background: var(--bg-surface);
  }

  .settings-header {
    padding: 16px 20px 10px;
    display: flex;
    justify-content: space-between;
    align-items: flex-start;
    gap: 12px;
  }

  .header-titles {
    min-width: 0;
    flex: 1;
  }

  .header-titles h2 {
    font-size: 20px;
  }

  .header-sub {
    margin: 2px 0 0;
    font-size: 12.5px;
    color: var(--ink-muted);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .tab-bar {
    display: flex;
    gap: 4px;
    padding: 0 20px;
    border-bottom: 1px solid var(--border-subtle);
    overflow-x: auto;
    scrollbar-width: none;
  }
  .tab-bar::-webkit-scrollbar {
    display: none;
  }

  .tab-bar button {
    background: none;
    border: 0;
    border-bottom: 2px solid transparent;
    padding: 9px 11px;
    font-weight: 600;
    font-size: 13.5px;
    color: var(--ink-secondary);
    cursor: pointer;
    white-space: nowrap;
    display: inline-flex;
    align-items: center;
    gap: 6px;
  }
  .tab-bar button.active {
    color: var(--ink-primary);
    border-bottom-color: var(--accent-terra);
  }

  .upd-dot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--accent-terra);
    display: inline-block;
  }

  .pref-card {
    padding: 16px;
    border-radius: var(--radius-md);
    background: #121513;
    border: 1px solid var(--border-subtle);
    display: flex;
    flex-direction: column;
    gap: 14px;
  }

  .pref-row {
    display: flex;
    justify-content: space-between;
    align-items: flex-start;
    gap: 14px;
  }

  .pref-copy {
    display: flex;
    flex-direction: column;
    gap: 4px;
    min-width: 0;
  }

  .switch-btn {
    width: 48px;
    height: 28px;
    border-radius: 999px;
    border: 1px solid var(--border-strong);
    background: #1c211e;
    padding: 2px;
    cursor: pointer;
    flex-shrink: 0;
    display: inline-flex;
    align-items: center;
    transition: background 0.16s ease, border-color 0.16s ease;
  }
  .switch-btn.on {
    background: var(--accent-terra);
    border-color: var(--accent-terra);
  }
  .switch-btn:disabled {
    opacity: 0.55;
    cursor: not-allowed;
  }

  .switch-knob {
    width: 22px;
    height: 22px;
    border-radius: 50%;
    background: #f4f0e6;
    transform: translateX(0);
    transition: transform 0.16s ease;
  }
  .switch-btn.on .switch-knob {
    transform: translateX(20px);
  }

  .pref-subrow {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    flex-wrap: wrap;
    padding-top: 10px;
    border-top: 1px solid var(--border-subtle);
  }

  .freq-label {
    font-size: 13.5px;
    font-weight: 600;
    color: var(--ink-primary);
  }

  .freq-select {
    width: auto;
    max-width: 100%;
    min-height: 38px;
    padding-right: 28px;
  }

  .pref-meta {
    font-size: 12.5px;
    color: var(--ink-muted);
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
  }

  .version-grid {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(180px, 1fr));
    gap: 12px;
    padding: 12px;
    border-radius: var(--radius-sm);
    background: #0d100e;
    border: 1px solid var(--border-subtle);
  }

  .ver-lbl {
    display: block;
    font-size: 11.5px;
    color: var(--ink-muted);
    margin-bottom: 3px;
  }

  .ver-val-row {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
  }

  .ver-link {
    color: var(--ink-primary);
    font-weight: 700;
    text-decoration: none;
  }
  .ver-link:hover {
    text-decoration: underline;
  }

  .ver-badge {
    font-size: 11px;
    font-weight: 600;
    padding: 2px 7px;
    border-radius: 999px;
  }
  .ver-badge.ok {
    background: rgba(132, 169, 140, 0.18);
    color: #b9e6c1;
    border: 1px solid rgba(132, 169, 140, 0.4);
  }
  .ver-badge.avail {
    background: rgba(230, 175, 46, 0.18);
    color: #f6df9d;
    border: 1px solid rgba(230, 175, 46, 0.45);
  }

  .upd-progress {
    display: flex;
    align-items: center;
    gap: 9px;
    padding: 10px 12px;
    border-radius: var(--radius-sm);
    background: rgba(60, 174, 163, 0.14);
    border: 1px solid rgba(60, 174, 163, 0.35);
    color: #bdf4ee;
    font-size: 13px;
  }

  .upd-actions {
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 10px;
    flex-wrap: wrap;
    padding-top: 4px;
  }

  .upd-btns {
    display: flex;
    gap: 8px;
    flex-wrap: wrap;
  }

  .muted {
    color: var(--ink-muted);
    font-size: 13px;
  }

  .settings-body {
    padding: 18px 20px 24px;
    display: flex;
    flex-direction: column;
    gap: 16px;
  }

  .banner {
    padding: 11px 14px;
    border-radius: var(--radius-sm);
    font-size: 13.5px;
    font-weight: 500;
  }
  .banner.ok {
    background: rgba(132, 169, 140, 0.18);
    border: 1px solid rgba(132, 169, 140, 0.45);
    color: #cff0d5;
  }
  .banner.err {
    background: rgba(226, 85, 85, 0.16);
    border: 1px solid rgba(226, 85, 85, 0.42);
    color: #ffc2c2;
  }

  .top-add-row {
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 12px;
    flex-wrap: wrap;
  }

  .subtext {
    margin: 0;
    color: var(--ink-secondary);
    font-size: 14px;
  }

  .remote-helper {
    padding: 14px;
    border-radius: var(--radius-md);
    background: #121513;
    border: 1px solid rgba(230, 175, 46, 0.35);
    display: flex;
    flex-direction: column;
    gap: 8px;
    font-size: 13.5px;
  }
  .remote-helper p {
    margin: 0;
    color: var(--ink-secondary);
  }

  .inline-row {
    display: flex;
    gap: 8px;
    flex-wrap: wrap;
  }
  .inline-row .input {
    flex: 1;
    min-width: 180px;
  }

  .account-list {
    display: flex;
    flex-direction: column;
    gap: 12px;
  }

  .empty-box {
    padding: 28px 18px;
    text-align: center;
    border: 1px dashed var(--border-strong);
    border-radius: var(--radius-md);
    color: var(--ink-secondary);
    font-size: 14px;
  }

  .acc-card {
    padding: 14px;
    border-radius: var(--radius-md);
    background: #121513;
    border: 1px solid var(--border-subtle);
    display: flex;
    flex-direction: column;
    gap: 11px;
  }

  .acc-top {
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 10px;
    flex-wrap: wrap;
  }

  .acc-identity {
    display: flex;
    align-items: center;
    gap: 11px;
    flex: 1 1 200px;
    min-width: 0;
    max-width: 100%;
  }

  .big-swatch {
    width: 12px;
    height: 34px;
    border-radius: 4px;
    flex-shrink: 0;
  }

  .acc-texts {
    flex: 1;
    min-width: 0;
  }

  .acc-title-row {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
    min-width: 0;
  }

  .acc-title-row strong {
    min-width: 0;
    overflow-wrap: anywhere;
  }

  .sync-pill {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    padding: 2px 8px;
    border-radius: 999px;
    font-size: 11.5px;
    font-weight: 600;
    color: #9be8e0;
    background: rgba(60, 174, 163, 0.16);
    border: 1px solid rgba(60, 174, 163, 0.4);
  }

  .mini-spin {
    width: 10px;
    height: 10px;
    border-radius: 50%;
    border: 1.8px solid rgba(155, 232, 224, 0.3);
    border-top-color: #9be8e0;
    animation: spin-acc 0.8s linear infinite;
  }

  @keyframes spin-acc {
    to {
      transform: rotate(360deg);
    }
  }

  .acc-sync-stage {
    margin-top: 2px;
    font-size: 12.5px;
    color: #9be8e0;
  }

  .acc-email {
    font-size: 13px;
    color: var(--ink-secondary);
    word-break: break-all;
  }

  .acc-buttons {
    display: flex;
    gap: 6px;
    flex-wrap: wrap;
  }

  .usage-wrap {
    display: flex;
    flex-direction: column;
    gap: 5px;
  }

  .usage-bar {
    height: 7px;
    background: #0a0c0b;
    border-radius: 4px;
    overflow: hidden;
  }
  .usage-bar div {
    height: 100%;
    border-radius: 4px;
  }

  .usage-label {
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
    font-size: 12.5px;
    color: var(--ink-secondary);
  }

  .acc-err {
    font-size: 13px;
    color: #ffa6a6;
  }

  .edit-drawer {
    padding-top: 10px;
    border-top: 1px solid var(--border-subtle);
    display: flex;
    align-items: center;
    gap: 10px;
    flex-wrap: wrap;
  }

  .edit-drawer .input {
    flex: 1;
    min-width: 170px;
  }

  .swatch-picker {
    display: flex;
    gap: 7px;
    flex-wrap: wrap;
  }

  .color-dot {
    width: 28px;
    height: 28px;
    border-radius: 6px;
    border: 2px solid transparent;
    cursor: pointer;
  }
  .color-dot.picked {
    border-color: #fff;
  }

  .edit-btns {
    display: flex;
    gap: 6px;
    margin-left: auto;
  }

  .mode-grid {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(195px, 1fr));
    gap: 10px;
  }

  .mode-card {
    text-align: left;
    padding: 14px;
    border-radius: var(--radius-md);
    border: 1px solid var(--border-subtle);
    background: #121513;
    cursor: pointer;
    display: flex;
    flex-direction: column;
    gap: 5px;
  }
  .mode-card span {
    font-size: 13px;
    color: var(--ink-secondary);
  }
  .mode-card.selected {
    border-color: var(--accent-terra);
    background: rgba(224, 109, 83, 0.1);
  }

  .priority-section {
    display: flex;
    flex-direction: column;
    gap: 7px;
  }

  .field-label {
    font-weight: 600;
    font-size: 13.5px;
  }

  .prio-row {
    display: flex;
    align-items: center;
    gap: 10px;
    padding: 9px 12px;
    border-radius: var(--radius-sm);
    background: #121513;
    border: 1px solid var(--border-subtle);
  }
  .prio-rank {
    color: var(--ink-muted);
    width: 20px;
  }
  .prio-name {
    flex: 1;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .session-footer-card {
    margin-top: 4px;
    padding: 12px 14px;
    border-radius: var(--radius-md);
    background: #121513;
    border: 1px solid var(--border-subtle);
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
  }

  .session-meta {
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 2px;
  }

  .session-meta strong {
    font-size: 13.5px;
  }

  .session-email {
    font-size: 12.5px;
    color: var(--ink-secondary);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  @media (max-width: 640px) {
    .settings-header {
      padding: 14px 16px 8px;
    }
    .header-titles h2 {
      font-size: 18px;
    }
    .tab-bar {
      padding: 0 12px;
      gap: 2px;
    }
    .tab-bar button {
      padding: 9px 9px;
      font-size: 13px;
    }
    .settings-body {
      padding: 14px 16px 20px;
      gap: 14px;
    }
    .top-add-row .btn {
      width: 100%;
    }
    .acc-card,
    .pref-card {
      padding: 12px;
    }
  }
  .prio-btns {
    display: flex;
    gap: 5px;
  }

  .form-footer {
    display: flex;
    justify-content: flex-end;
    gap: 8px;
  }

  .adv-details {
    margin-top: 8px;
    padding-top: 12px;
    border-top: 1px solid var(--border-subtle);
    font-size: 13px;
    color: var(--ink-secondary);
  }
  .adv-details summary {
    cursor: pointer;
    font-weight: 600;
  }
  .adv-body {
    margin-top: 12px;
    display: flex;
    flex-direction: column;
    gap: 12px;
  }
  .adv-row {
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 10px;
    flex-wrap: wrap;
    padding: 12px;
    border-radius: var(--radius-sm);
    background: #121513;
    border: 1px solid var(--border-subtle);
  }
  .oauth-mini {
    display: flex;
    flex-direction: column;
    gap: 8px;
    padding: 12px;
    border-radius: var(--radius-sm);
    background: #121513;
    border: 1px solid var(--border-subtle);
  }
</style>
