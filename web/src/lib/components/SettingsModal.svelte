<script lang="ts">
  import { onMount } from 'svelte'
  import { apiRequest, formatBytes, TILE_COLORS } from '../api'
  import type { DriveAccount, MeshStatus, OAuthConfigView, RoutingPolicy } from '../types'

  let {
    initialTab = 'drives',
    accounts,
    routingPolicy,
    tailscale,
    onTabChange,
    onClose,
    onRefreshAll,
  }: {
    initialTab?: 'drives' | 'routing' | 'oauth' | 'tailscale'
    accounts: DriveAccount[]
    routingPolicy: RoutingPolicy
    tailscale: MeshStatus
    onTabChange?: (tab: 'drives' | 'routing' | 'oauth' | 'tailscale') => void
    onClose: () => void
    onRefreshAll: () => Promise<void>
  } = $props()

  let activeTab = $state<'drives' | 'routing'>('drives')
  let notice = $state('')
  let errMsg = $state('')
  let busy = $state(false)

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

  // Account nickname/color edit state
  let editingAccountId = $state<string | null>(null)
  let editAlias = $state('')
  let editColor = $state('#E06D53')

  // Routing form state
  let routeMode = $state<RoutingPolicy['mode']>('most_available')
  let orderedIds = $state<string[]>([])

  $effect(() => {
    activeTab = initialTab === 'routing' ? 'routing' : 'drives'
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

  function selectTab(tab: 'drives' | 'routing') {
    activeTab = tab
    onTabChange?.(tab)
  }

  onMount(() => {
    apiRequest<OAuthConfigView>('/api/oauth/config')
      .then((cfg) => {
        oauthConfigured = cfg.configured
        hasBuiltinOAuth = Boolean(cfg.hasBuiltin)
        usingBuiltinOAuth = Boolean(cfg.usingBuiltin)
        hasClientSecret = cfg.hasClientSecret
        clientId = cfg.clientId
        redirectUri = cfg.redirectUri || cfg.defaultRedirectUri
        scopeMode = cfg.scopeMode || 'drive_metadata'
        oauthLoaded = true
      })
      .catch(() => undefined)

    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onClose()
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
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
      flashNotice('Google account connected!')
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
      flashNotice('Files refreshed from Google Drive.')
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
    <header class="settings-header">
      <h2>Google Accounts</h2>
      <button class="btn btn-sm btn-ghost" onclick={onClose} aria-label="Close">✕</button>
    </header>

    <nav class="tab-bar">
      <button class:active={activeTab === 'drives'} onclick={() => selectTab('drives')}>
        Accounts ({accounts.length})
      </button>
      <button class:active={activeTab === 'routing'} onclick={() => selectTab('routing')}>
        Upload Settings
      </button>
    </nav>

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
                      <strong>{acc.email}</strong>
                      {#if acc.alias && acc.alias !== acc.email && acc.alias !== acc.displayName}
                        <div class="acc-email">{acc.alias}</div>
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
                    <button class="btn btn-sm" onclick={() => syncSingleAccount(acc.id)} disabled={busy}>
                      Refresh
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
        <details class="adv-details" open={!oauthConfigured}>
          <summary>Advanced setup & backup</summary>
          <div class="adv-body">
            <div class="adv-row">
              <div>
                <strong>Database Backup</strong>
                <p class="subtext">Download a copy of the local file index.</p>
              </div>
              <a class="btn btn-sm" href="/api/system/backup" download>Download Backup</a>
            </div>

            <div class="adv-row">
              <div>
                <strong>Remote Access (Tailscale)</strong>
                <p class="subtext">
                  {#if tailscale.detected}
                    Active on <code>http://{tailscale.ipv4[0]}:8480</code>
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
  .settings-header {
    padding: 18px 20px 12px;
    display: flex;
    justify-content: space-between;
    align-items: center;
  }

  .tab-bar {
    display: flex;
    gap: 6px;
    padding: 0 20px;
    border-bottom: 1px solid var(--border-subtle);
  }

  .tab-bar button {
    background: none;
    border: 0;
    border-bottom: 2px solid transparent;
    padding: 10px 12px;
    font-weight: 600;
    font-size: 14px;
    color: var(--ink-secondary);
    cursor: pointer;
  }
  .tab-bar button.active {
    color: var(--ink-primary);
    border-bottom-color: var(--accent-terra);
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
    min-width: 0;
  }

  .big-swatch {
    width: 14px;
    height: 36px;
    border-radius: 4px;
    flex-shrink: 0;
  }

  .acc-texts {
    min-width: 0;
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
