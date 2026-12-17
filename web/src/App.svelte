<script lang="ts">
  import { onMount, untrack } from 'svelte'
  import { apiRequest, formatBytes, setCSRFToken, uploadFileWithProgress } from './lib/api'
  import {
    buildURL,
    parseLocation,
    type NavSection,
    type RouteState,
    type SettingsTab,
  } from './lib/router'
  import FileTree from './lib/components/FileTree.svelte'
  import PreviewModal from './lib/components/PreviewModal.svelte'
  import SettingsModal from './lib/components/SettingsModal.svelte'
  import UploadDrawer from './lib/components/UploadDrawer.svelte'
  import type {
    BootstrapState,
    DriveAccount,
    FileItem,
    MeshStatus,
    PoolSummary,
    RoutingPolicy,
    UploadJob,
  } from './lib/types'

  let bootLoading = $state(true)
  let hasOwner = $state(false)
  let allowSignup = $state(true)
  let hasBuiltinOAuth = $state(false)
  let authenticated = $state(false)
  let username = $state('')
  let isAdmin = $state(true)
  let appVersion = $state('')
  let tailscale = $state<MeshStatus>({
    detected: false,
    ipv4: [],
    ipv6: [],
    tailscaleOnlyMode: false,
    listenAddr: '127.0.0.1:8480',
  })

  // Auth state (Google Sign-In primary; local password fallback only if built without OAuth credentials)
  let authMode = $state<'login' | 'register'>('login')
  let authUser = $state('')
  let authPass = $state('')
  let authBusy = $state(false)
  let authErr = $state('')
  let showRemoteLoginPaste = $state(false)
  let remoteLoginCallbackUrl = $state('')

  // URL-synchronized route state
  let navSection = $state<NavSection>('files')
  let currentFolderId = $state('')
  let selectedAccountId = $state('')
  let searchQuery = $state('')
  let previewFileId = $state('')
  let activeSettingsTab = $state<SettingsTab | null>(null)

  let pushedPreviewHistory = false
  let pushedSettingsHistory = false

  // Tree expansion & refresh trigger state
  let expandedIds = $state<Set<string>>(new Set())
  let treeRefreshVersion = $state(0)
  let totalFolderCount = $state(0)
  let treeReportedActiveFiles = $state(-1)
  let lastAccountSyncSig = ''
  let lastReconcilePair = ''
  let componentMounted = true

  // Workspace data
  let accounts = $state<DriveAccount[]>([])
  let pool = $state<PoolSummary>({
    accountCount: 0,
    totalBytes: 0,
    usedBytes: 0,
    availableBytes: 0,
    managedFiles: 0,
    managedBytes: 0,
    hasUnlimited: false,
    syncingCount: 0,
    anySyncing: false,
  })
  let routingPolicy = $state<RoutingPolicy>({ mode: 'most_available', roundRobinCursor: 0 })

  let uploadTargetAccountId = $state('')
  let pendingUploadFolderId = $state<string | null>(null)
  let fileInputEl = $state<HTMLInputElement | null>(null)
  let searchInputEl = $state<HTMLInputElement | null>(null)
  let mobileSearchInputEl = $state<HTMLInputElement | null>(null)
  let fileTreeRef = $state<ReturnType<typeof FileTree> | null>(null)

  let syncingRequestBusy = $state(false)

  let previewFile = $state<FileItem | null>(null)
  let toast = $state<{ kind: 'ok' | 'err'; text: string } | null>(null)

  let dragDepth = $state(0)
  let uploadJobs = $state<UploadJob[]>([])
  let dockCollapsed = $state(false)

  let legacyScopeAccounts = $derived(accounts.filter((a) => a.scopeMode === 'drive_file'))
  let syncingAccounts = $derived(accounts.filter((a) => Boolean(a.syncing)))
  let anyAccountSyncing = $derived(syncingAccounts.length > 0 || Boolean(pool.anySyncing))
  let poolUsagePct = $derived.by(() => {
    if (pool.hasUnlimited || pool.totalBytes <= 0) return 0
    return Math.min(100, Math.max(0, Math.round((pool.usedBytes / pool.totalBytes) * 100)))
  })

  // Guarantee FileTree never stays stale if background Drive sync finished between initial mount and account poll
  $effect(() => {
    if (!authenticated || anyAccountSyncing || selectedAccountId !== '') return
    const reported = treeReportedActiveFiles
    const expected = pool.managedFiles
    if (reported < 0) return
    if (expected !== reported) {
      const pair = `${expected}:${reported}`
      if (lastReconcilePair !== pair) {
        lastReconcilePair = pair
        untrack(() => {
          treeRefreshVersion += 1
        })
      }
    } else {
      lastReconcilePair = ''
    }
  })

  // Live background Drive sync polling: updates progress stages and refreshes visible tree when complete.
  // Note: Do NOT gate post-await work on the $effect teardown flag, because Svelte 5 flushes the
  // anyAccountSyncing -> false teardown microtask BEFORE the `await loadAccounts()` continuation resumes!
  $effect(() => {
    if (!authenticated || !anyAccountSyncing) return

    let timerActive = true
    let polling = false

    const interval = setInterval(async () => {
      if (!timerActive || polling || !componentMounted) return
      polling = true
      try {
        const prevSyncingIds = new Set(accounts.filter((a) => a.syncing).map((a) => a.id))
        const prevManagedFiles = pool.managedFiles
        const verBefore = treeRefreshVersion

        await loadAccounts()
        if (!componentMounted || !authenticated) return

        const nowSyncingIds = new Set(accounts.filter((a) => a.syncing).map((a) => a.id))
        let finishedAny = false
        const finishedErrors: string[] = []
        for (const id of prevSyncingIds) {
          if (!nowSyncingIds.has(id)) {
            finishedAny = true
            const acc = accounts.find((a) => a.id === id)
            if (acc?.lastError) {
              finishedErrors.push(`${acc.email}: ${acc.lastError}`)
            }
          }
        }

        if ((finishedAny || pool.managedFiles !== prevManagedFiles) && treeRefreshVersion === verBefore) {
          treeRefreshVersion += 1
        }

        if (prevSyncingIds.size > 0 && nowSyncingIds.size === 0) {
          if (finishedErrors.length > 0) {
            showToast('err', `Sync finished with errors: ${finishedErrors.join('; ')}`)
          } else {
            showToast('ok', 'Google Drive sync complete!')
          }
        }
      } catch {
        // transient network hiccup during poll; retry next tick
      } finally {
        polling = false
      }
    }, 1200)

    return () => {
      timerActive = false
      clearInterval(interval)
    }
  })

  onMount(() => {
    const params = new URLSearchParams(window.location.search)
    const oauthState = params.get('oauth')
    if (oauthState === 'connected') {
      const email = params.get('email') || 'Google Drive'
      showToast('ok', `Connected ${email} — syncing Drive in the background…`)
      window.history.replaceState(null, '', '/files')
    } else if (oauthState === 'error') {
      const reason = params.get('reason') || 'cancelled'
      authErr = reason
      showToast('err', `Google sign-in failed: ${reason}`)
      window.history.replaceState(null, '', '/files')
    }

    const initialRoute = parseLocation()
    if (initialRoute.section === 'activity') initialRoute.section = 'files'
    syncStateVars(initialRoute)
    const canonical = buildURL(initialRoute)
    if (window.location.pathname + window.location.search !== canonical) {
      window.history.replaceState(null, '', canonical)
    }

    const onPopState = () => {
      pushedPreviewHistory = false
      pushedSettingsHistory = false
      const target = parseLocation()
      if (target.section === 'activity') target.section = 'files'
      void applyRouteTransition(target)
    }

    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        dragDepth = 0
        if (!authenticated) return
        if (activeSettingsTab !== null) {
          e.preventDefault()
          closeSettings()
          return
        }
        if (previewFile) {
          e.preventDefault()
          closePreview()
          return
        }
      }
      if (
        e.key === '/' &&
        authenticated &&
        !previewFile &&
        activeSettingsTab === null &&
        document.activeElement?.tagName !== 'INPUT' &&
        document.activeElement?.tagName !== 'TEXTAREA' &&
        document.activeElement?.tagName !== 'SELECT'
      ) {
        e.preventDefault()
        const target = window.matchMedia('(max-width: 820px)').matches
          ? mobileSearchInputEl
          : searchInputEl
        target?.focus()
      }
    }

    window.addEventListener('popstate', onPopState)
    window.addEventListener('keydown', onKeyDown)
    void loadBootstrap()

    return () => {
      componentMounted = false
      window.removeEventListener('popstate', onPopState)
      window.removeEventListener('keydown', onKeyDown)
    }
  })

  function showToast(kind: 'ok' | 'err', text: string) {
    toast = { kind, text }
    setTimeout(() => {
      if (toast?.text === text) toast = null
    }, 3600)
  }

  function snapshotRoute(): RouteState {
    return {
      section: navSection,
      folderId: currentFolderId,
      accountId: selectedAccountId,
      kind: '',
      q: searchQuery,
      previewId: previewFileId,
      settingsTab: activeSettingsTab,
    }
  }

  $effect(() => {
    if (!authenticated) {
      document.title = 'Tessera'
    } else if (previewFile) {
      document.title = `${previewFile.name} · Tessera`
    } else if (navSection === 'trash') {
      document.title = 'Trash · Tessera'
    } else {
      document.title = 'My Drive Files · Tessera'
    }
  })

  function syncStateVars(r: RouteState) {
    navSection = r.section
    currentFolderId = r.folderId
    selectedAccountId = r.accountId
    searchQuery = r.q
    previewFileId = r.previewId
    activeSettingsTab = r.settingsTab
  }

  async function applyRouteTransition(next: RouteState) {
    syncStateVars(next)
    if (!authenticated) return
    await resolvePreviewTarget(next.previewId)
  }

  function navigate(patch: Partial<RouteState>, opts: { replace?: boolean } = {}) {
    const next: RouteState = {
      ...snapshotRoute(),
      ...patch,
    }
    if (next.section !== 'files') {
      next.folderId = ''
    }
    const targetURL = buildURL(next)
    const currentURL = window.location.pathname + window.location.search
    if (targetURL !== currentURL) {
      if (opts.replace) {
        window.history.replaceState(null, '', targetURL)
      } else {
        window.history.pushState(null, '', targetURL)
      }
    }
    void applyRouteTransition(next)
  }

  async function resolvePreviewTarget(targetId: string) {
    if (!targetId) {
      previewFile = null
      return
    }
    if (previewFile?.id === targetId) return
    try {
      const res = await apiRequest<{ file: FileItem }>(`/api/files/${encodeURIComponent(targetId)}`)
      if (previewFileId === targetId) {
        previewFile = res.file
      }
    } catch {
      previewFile = null
    }
  }

  function openPreview(file: FileItem) {
    previewFile = file
    pushedPreviewHistory = true
    navigate({ previewId: file.id })
  }

  function closePreview() {
    if (pushedPreviewHistory && previewFileId) {
      pushedPreviewHistory = false
      window.history.back()
      return
    }
    pushedPreviewHistory = false
    navigate({ previewId: '' }, { replace: true })
  }

  function openSettings(tab: SettingsTab = 'drives') {
    const alreadyOpen = activeSettingsTab !== null
    if (!alreadyOpen) pushedSettingsHistory = true
    navigate({ settingsTab: tab }, { replace: alreadyOpen })
  }

  function closeSettings() {
    if (pushedSettingsHistory && activeSettingsTab !== null) {
      pushedSettingsHistory = false
      window.history.back()
      return
    }
    pushedSettingsHistory = false
    navigate({ settingsTab: null }, { replace: true })
  }

  function toggleFolder(id: string) {
    const next = new Set(expandedIds)
    if (next.has(id)) next.delete(id)
    else next.add(id)
    expandedIds = next
  }

  function collapseAllFolders() {
    expandedIds = new Set()
  }

  async function loadBootstrap() {
    bootLoading = true
    try {
      const data = await apiRequest<BootstrapState>('/api/bootstrap')
      hasOwner = data.hasOwner
      allowSignup = data.allowSignup !== false
      hasBuiltinOAuth = Boolean(data.hasBuiltinOAuth)
      authenticated = data.authenticated
      username = data.username || ''
      isAdmin = data.isAdmin !== false
      appVersion = data.version || ''
      tailscale = data.tailscale
      authMode = data.hasOwner ? 'login' : 'register'
      if (data.csrfToken) setCSRFToken(data.csrfToken)
      if (data.authenticated) {
        await refreshWorkspace()
        await resolvePreviewTarget(previewFileId)
      }
    } catch (err: any) {
      authErr = err.message || 'Could not reach server'
    } finally {
      bootLoading = false
    }
  }

  async function startGoogleLogin() {
    authBusy = true
    authErr = ''
    try {
      const res = await apiRequest<{ authUrl: string; redirectUri: string }>('/api/auth/google/start', {
        method: 'POST',
        body: JSON.stringify({}),
      })
      const isRemoteLocalhostRedirect =
        window.location.hostname !== 'localhost' &&
        window.location.hostname !== '127.0.0.1' &&
        res.redirectUri.includes('localhost')
      if (isRemoteLocalhostRedirect) {
        showRemoteLoginPaste = true
        window.open(res.authUrl, '_blank', 'noopener')
        authBusy = false
      } else {
        window.location.href = res.authUrl
        setTimeout(() => {
          authBusy = false
        }, 1500)
      }
    } catch (err: any) {
      authErr = err.message || 'Could not start Google Sign-In'
      authBusy = false
    }
  }

  async function submitRemoteGoogleLogin(e: Event) {
    e.preventDefault()
    authBusy = true
    authErr = ''
    try {
      const res = await apiRequest<{
        username?: string
        csrfToken?: string
        isAdmin?: boolean
        email?: string
        needsConsentUrl?: string
      }>('/api/auth/google/manual-exchange', {
        method: 'POST',
        body: JSON.stringify({ callbackUrl: remoteLoginCallbackUrl }),
      })
      if (res.needsConsentUrl) {
        remoteLoginCallbackUrl = ''
        window.open(res.needsConsentUrl, '_blank', 'noopener')
        showToast('ok', 'Please confirm Drive access in the opened Google tab, then paste the new URL.')
        authBusy = false
        return
      }
      if (res.csrfToken) setCSRFToken(res.csrfToken)
      username = res.username || res.email || ''
      isAdmin = res.isAdmin !== false
      hasOwner = true
      remoteLoginCallbackUrl = ''
      showRemoteLoginPaste = false
      await refreshWorkspace()
      await resolvePreviewTarget(previewFileId)
      authenticated = true
      if (res.email) {
        showToast('ok', `Signed in as ${res.email} — syncing Drive in the background…`)
      }
    } catch (err: any) {
      authErr = err.message || 'Failed to complete Google Sign-In'
    } finally {
      authBusy = false
    }
  }

  async function submitAuth(e: Event) {
    e.preventDefault()
    authBusy = true
    authErr = ''
    try {
      const isRegister = !hasOwner || authMode === 'register'
      const endpoint = !hasOwner
        ? '/api/auth/setup'
        : isRegister
          ? '/api/auth/register'
          : '/api/auth/login'
      const res = await apiRequest<{ username: string; csrfToken: string; isAdmin?: boolean }>(endpoint, {
        method: 'POST',
        body: JSON.stringify({ username: authUser, password: authPass }),
      })
      setCSRFToken(res.csrfToken)
      username = res.username
      isAdmin = res.isAdmin !== false
      hasOwner = true
      authMode = 'login'
      authPass = ''
      await refreshWorkspace()
      await resolvePreviewTarget(previewFileId)
      authenticated = true
    } catch (err: any) {
      authErr = err.message
    } finally {
      authBusy = false
    }
  }

  async function logout() {
    try {
      await apiRequest('/api/auth/logout', { method: 'POST' })
    } catch {
      // ignore
    }
    authenticated = false
    authMode = 'login'
    authUser = username
    authPass = ''
    showRemoteLoginPaste = false
    remoteLoginCallbackUrl = ''
    setCSRFToken('')
    accounts = []
    pool = {
      accountCount: 0,
      totalBytes: 0,
      usedBytes: 0,
      availableBytes: 0,
      managedFiles: 0,
      managedBytes: 0,
      hasUnlimited: false,
      syncingCount: 0,
      anySyncing: false,
    }
    expandedIds = new Set()
    totalFolderCount = 0
    treeReportedActiveFiles = -1
    lastAccountSyncSig = ''
    lastReconcilePair = ''
    uploadTargetAccountId = ''
    pendingUploadFolderId = null
    previewFile = null
    previewFileId = ''
    activeSettingsTab = null
    pushedPreviewHistory = false
    pushedSettingsHistory = false
    uploadJobs = []
    dragDepth = 0
    navSection = 'files'
    currentFolderId = ''
    selectedAccountId = ''
    searchQuery = ''
    window.history.replaceState(null, '', '/files')
  }

  async function loadAccounts() {
    const res = await apiRequest<{
      accounts: DriveAccount[]
      pool: PoolSummary
      routingPolicy: RoutingPolicy
    }>('/api/accounts')

    const nextSig =
      `${res.pool.managedFiles}:${res.pool.managedBytes}|` +
      res.accounts
        .map((a) => `${a.id}:${Boolean(a.syncing)}:${a.managedFiles}:${a.lastSyncedAt ?? ''}`)
        .join('|')
    const shouldBumpTree = lastAccountSyncSig !== '' && lastAccountSyncSig !== nextSig
    lastAccountSyncSig = nextSig

    accounts = res.accounts
    pool = res.pool
    routingPolicy = res.routingPolicy
    if (shouldBumpTree) {
      treeRefreshVersion += 1
    }
    if (uploadTargetAccountId && !res.accounts.some((a) => a.id === uploadTargetAccountId)) {
      uploadTargetAccountId = ''
    }
    if (selectedAccountId && !res.accounts.some((a) => a.id === selectedAccountId)) {
      navigate({ accountId: '' }, { replace: true })
    }
  }

  async function refreshWorkspace() {
    const before = treeRefreshVersion
    await loadAccounts()
    if (treeRefreshVersion === before) {
      treeRefreshVersion += 1
    }
  }

  async function syncAllDrives() {
    syncingRequestBusy = true
    try {
      await apiRequest('/api/accounts/sync-all', { method: 'POST' })
      await loadAccounts()
      showToast('ok', 'Syncing Google Drives in the background…')
    } catch (err: any) {
      showToast('err', err.message)
    } finally {
      syncingRequestBusy = false
    }
  }

  function handleSearchInput(q: string) {
    searchQuery = q
    const next: RouteState = { ...snapshotRoute(), q }
    window.history.replaceState(null, '', buildURL(next))
  }

  function onSearchInputKeyDown(e: KeyboardEvent) {
    if (e.key === 'Escape' && searchQuery) {
      e.preventDefault()
      handleSearchInput('')
      return
    }
    fileTreeRef?.handleSearchKeyDown(e)
  }

  function triggerUploadPicker(folderId: string | null) {
    if (accounts.length === 0) {
      openSettings('drives')
      return
    }
    pendingUploadFolderId = folderId
    if (folderId) {
      const next = new Set(expandedIds)
      next.add(folderId)
      expandedIds = next
    }
    fileInputEl?.click()
  }

  async function enqueueUploads(input: FileList | File[], explicitFolderId?: string | null) {
    const arr = Array.from(input)
    if (arr.length === 0) return
    if (accounts.length === 0) {
      openSettings('drives')
      return
    }

    dockCollapsed = false
    const targetFolder =
      explicitFolderId !== undefined
        ? explicitFolderId
        : navSection === 'files'
          ? currentFolderId || null
          : null
    const pinnedAcc = uploadTargetAccountId || null

    const createdJobs: UploadJob[] = arr.map((f, idx) => ({
      id: `${Date.now()}-${idx}-${f.name}`,
      fileName: f.name,
      sizeBytes: f.size,
      progress: 0,
      status: 'queued',
    }))
    uploadJobs = [...createdJobs, ...uploadJobs]

    for (let i = 0; i < arr.length; i++) {
      const file = arr[i]
      const jobId = createdJobs[i].id
      updateJob(jobId, { status: 'uploading', progress: 1 })
      try {
        const uploaded = await uploadFileWithProgress(
          file,
          { folderId: targetFolder, targetAccountId: pinnedAcc },
          (pct) => updateJob(jobId, { progress: pct })
        )
        updateJob(jobId, {
          status: 'done',
          progress: 100,
          routedAlias: uploaded.accountAlias,
          routedEmail: uploaded.accountEmail,
          routedColor: uploaded.accountColor,
        })
        await refreshWorkspace()
      } catch (err: any) {
        updateJob(jobId, {
          status: 'error',
          errorMessage: err.message || 'Upload failed',
        })
      }
    }
  }

  function updateJob(id: string, patch: Partial<UploadJob>) {
    uploadJobs = uploadJobs.map((j) => (j.id === id ? { ...j, ...patch } : j))
  }
</script>

<svelte:window
  ondragenter={(e) => {
    if (authenticated && e.dataTransfer?.types.includes('Files')) {
      e.preventDefault()
      dragDepth += 1
    }
  }}
  ondragover={(e) => {
    if (authenticated) e.preventDefault()
  }}
  ondragleave={(e) => {
    if (authenticated) {
      e.preventDefault()
      if (e.relatedTarget === null) {
        dragDepth = 0
      } else {
        dragDepth = Math.max(0, dragDepth - 1)
      }
    }
  }}
  ondragend={() => {
    dragDepth = 0
  }}
  onblur={() => {
    dragDepth = 0
  }}
  ondrop={(e) => {
    if (!authenticated) return
    e.preventDefault()
    dragDepth = 0
    if (e.dataTransfer?.files && e.dataTransfer.files.length > 0) {
      void enqueueUploads(e.dataTransfer.files)
    }
  }}
/>

{#if toast}
  <div class="toast-banner" class:err={toast.kind === 'err'}>
    <span>{toast.text}</span>
    <button onclick={() => (toast = null)} aria-label="Dismiss">✕</button>
  </div>
{/if}

{#if bootLoading}
  <main class="center-screen">
    <div class="loader-tile">Loading your files…</div>
  </main>

{:else if !authenticated}
  {@const creatingAccount = !hasOwner || authMode === 'register'}
  <main class="center-screen">
    {#if hasBuiltinOAuth}
      <section class="compact-auth">
        <div class="auth-brand">
          <span class="brand-mark"></span>
          <h1>My Drive Files</h1>
        </div>

        <p class="auth-sub">
          Sign in with Google to open your isolated vault and index your Google Drive automatically. You can link extra Google Drives anytime after signing in.
        </p>

        {#if authErr}
          <div class="auth-error">{authErr}</div>
        {/if}

        <button
          type="button"
          class="google-signin-btn"
          onclick={startGoogleLogin}
          disabled={authBusy}
        >
          <svg class="google-g" viewBox="0 0 24 24" aria-hidden="true">
            <path
              fill="#4285F4"
              d="M23.49 12.27c0-.79-.07-1.54-.19-2.27H12v4.51h6.47c-.29 1.48-1.14 2.73-2.4 3.58v3h3.86c2.26-2.09 3.56-5.17 3.56-8.82z"
            />
            <path
              fill="#34A853"
              d="M12 24c3.24 0 5.95-1.08 7.93-2.91l-3.86-3c-1.08.72-2.45 1.16-4.07 1.16-3.13 0-5.78-2.11-6.73-4.96H1.29v3.09C3.26 21.3 7.31 24 12 24z"
            />
            <path
              fill="#FBBC05"
              d="M5.27 14.29c-.25-.72-.38-1.49-.38-2.29s.14-1.57.38-2.29V6.62H1.29a11.99 11.99 0 0 0 0 10.76l3.98-3.09z"
            />
            <path
              fill="#EA4335"
              d="M12 4.75c1.77 0 3.35.61 4.6 1.8l3.42-3.42C17.95 1.19 15.24 0 12 0 7.31 0 3.26 2.7 1.29 6.62l3.98 3.09c.95-2.85 3.6-4.96 6.73-4.96z"
            />
          </svg>
          <span>{authBusy ? 'Redirecting to Google…' : 'Continue with Google'}</span>
        </button>

        {#if showRemoteLoginPaste}
          <form class="remote-login-box" onsubmit={submitRemoteGoogleLogin}>
            <strong>Finish signing in on this device</strong>
            <p>
              After clicking Allow on Google in the other tab, copy the address bar link starting with
              <code>http://localhost</code> and paste it here:
            </p>
            <div class="remote-login-row">
              <input
                class="input"
                placeholder="Paste http://localhost:8480/... link"
                bind:value={remoteLoginCallbackUrl}
                required
              />
              <button class="btn btn-primary" type="submit" disabled={authBusy}>Finish</button>
            </div>
          </form>
        {/if}

        <p class="auth-footnote">
          Metadata-only Drive indexing · Dedicated per-user SQLite database
        </p>
      </section>
    {:else}
      <form class="compact-auth" onsubmit={submitAuth}>
        <div class="auth-brand">
          <span class="brand-mark"></span>
          <h1>My Drive Files</h1>
        </div>

        {#if hasOwner && allowSignup}
          <div class="auth-tabs" role="tablist" aria-label="Authentication mode">
            <button
              type="button"
              role="tab"
              aria-selected={authMode === 'login'}
              class="auth-tab"
              class:active={authMode === 'login'}
              onclick={() => {
                authMode = 'login'
                authErr = ''
              }}
            >
              Sign In
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={authMode === 'register'}
              class="auth-tab"
              class:active={authMode === 'register'}
              onclick={() => {
                authMode = 'register'
                authErr = ''
              }}
            >
              Create Account
            </button>
          </div>
        {/if}

        <p class="auth-sub">
          {creatingAccount
            ? 'Create an account with your own isolated SQLite vault.'
            : 'Sign in to view all your connected Google Drive files.'}
        </p>

        {#if authErr}
          <div class="auth-error">{authErr}</div>
        {/if}

        <label class="auth-lbl">
          <span>Username</span>
          <input
            class="input"
            placeholder={creatingAccount ? 'Choose a username' : 'Your username'}
            bind:value={authUser}
            autocomplete="username"
            minlength="2"
            maxlength="64"
            required
          />
        </label>

        <label class="auth-lbl">
          <span>Password</span>
          <input
            class="input"
            type="password"
            placeholder={creatingAccount ? 'At least 8 characters' : 'Your password'}
            bind:value={authPass}
            autocomplete={creatingAccount ? 'new-password' : 'current-password'}
            minlength="8"
            required
          />
        </label>

        <button class="btn btn-primary auth-submit" type="submit" disabled={authBusy}>
          {authBusy
            ? creatingAccount
              ? 'Creating vault…'
              : 'Signing in…'
            : creatingAccount
              ? 'Create Account'
              : 'Sign In'}
        </button>
      </form>
    {/if}
  </main>

{:else}
  <div class="app-frame">
    {#if dragDepth > 0}
      <div class="drop-overlay">Drop files anywhere to upload</div>
    {/if}

    <!-- Responsive Header -->
    <header class="topbar">
      <div class="bar-primary">
        <button
          class="brand-btn"
          onclick={() => navigate({ section: 'files', folderId: '', accountId: '', q: '', previewId: '' })}
        >
          <span class="brand-mark"></span>
          <strong>My Drives</strong>
        </button>

        <!-- Search input (inline on desktop, full-width second row on mobile) -->
        <div class="search-box desktop-search">
          <svg class="search-ico" viewBox="0 0 16 16" aria-hidden="true">
            <path
              fill="currentColor"
              d="M11.74 10.34a5.5 5.5 0 1 0-1.4 1.4l3.38 3.38a1 1 0 0 0 1.41-1.41l-3.39-3.37ZM7 11a4 4 0 1 1 0-8 4 4 0 0 1 0 8Z"
            />
          </svg>
          <input
            bind:this={searchInputEl}
            class="search-in"
            type="search"
            aria-label="Search files and folders"
            placeholder="Fuzzy search files, folders, @email… (press /)"
            value={searchQuery}
            oninput={(e) => handleSearchInput((e.currentTarget as HTMLInputElement).value)}
            onkeydown={onSearchInputKeyDown}
          />
          {#if searchQuery}
            <button class="clear-q" onclick={() => handleSearchInput('')} aria-label="Clear search">✕</button>
          {/if}
        </div>

        <div class="top-actions">
          <input
            bind:this={fileInputEl}
            type="file"
            multiple
            hidden
            onchange={(e) => {
              const list = (e.currentTarget as HTMLInputElement).files
              if (list && list.length > 0) void enqueueUploads(list, pendingUploadFolderId)
              pendingUploadFolderId = null
              ;(e.currentTarget as HTMLInputElement).value = ''
            }}
          />

          {#if accounts.length > 1}
            <select
              class="route-select desktop-route-select"
              bind:value={uploadTargetAccountId}
              aria-label="Choose which Google account email receives uploads"
            >
              <option value="">Auto-pick Drive</option>
              {#each accounts as acc (acc.id)}
                <option value={acc.id}>
                  {acc.email}{acc.availableBytes !== null ? ` (${formatBytes(acc.availableBytes)} free)` : ''}
                </option>
              {/each}
            </select>
          {/if}

          <button class="btn btn-sm btn-primary upload-top-btn" onclick={() => triggerUploadPicker(currentFolderId || null)}>
            <svg class="act-svg" viewBox="0 0 16 16" aria-hidden="true">
              <path
                fill="currentColor"
                d="M8 2a.75.75 0 0 1 .75.75v4.5h4.5a.75.75 0 0 1 0 1.5h-4.5v4.5a.75.75 0 0 1-1.5 0v-4.5h-4.5a.75.75 0 0 1 0-1.5h4.5v-4.5A.75.75 0 0 1 8 2Z"
              />
            </svg>
            <span>Upload</span>
          </button>

          <button
            class="btn btn-sm top-icon-pill"
            onclick={syncAllDrives}
            disabled={syncingRequestBusy || anyAccountSyncing || accounts.length === 0}
            title="Refresh file list from Google Drive"
            aria-label={anyAccountSyncing ? 'Syncing Google Drive' : 'Refresh Google Drive'}
          >
            <svg class="act-svg" class:spinning={anyAccountSyncing} viewBox="0 0 16 16" aria-hidden="true">
              <path
                fill="currentColor"
                d="M13.65 2.35a.75.75 0 0 1 .75.75v3.5a.75.75 0 0 1-.75.75h-3.5a.75.75 0 0 1 0-1.5h1.81a5.25 5.25 0 1 0 1.24 4.35.75.75 0 0 1 1.48.24A6.75 6.75 0 1 1 12.9 4.78V3.1a.75.75 0 0 1 .75-.75Z"
              />
            </svg>
            <span class="top-btn-label">{anyAccountSyncing ? 'Syncing…' : 'Refresh'}</span>
          </button>

          <button
            class="btn btn-sm top-icon-pill"
            onclick={() => openSettings('drives')}
            title="Settings & Accounts"
            aria-label="Settings & Accounts"
          >
            <svg class="act-svg" viewBox="0 0 16 16" aria-hidden="true">
              <path
                fill="currentColor"
                d="M6.86 1.5a1.15 1.15 0 0 1 2.28 0l.18 1.07c.35.11.68.25.99.42l.9-.61a1.15 1.15 0 0 1 1.61.3l.64 1.1a1.15 1.15 0 0 1-.3 1.56l-.86.67c.05.33.05.67 0 1l.86.67a1.15 1.15 0 0 1 .3 1.56l-.64 1.1a1.15 1.15 0 0 1-1.61.3l-.9-.61c-.31.17-.64.31-.99.42l-.18 1.07a1.15 1.15 0 0 1-2.28 0l-.18-1.07a4.96 4.96 0 0 1-.99-.42l-.9.61a1.15 1.15 0 0 1-1.61-.3l-.64-1.1a1.15 1.15 0 0 1 .3-1.56l.86-.67a4.8 4.8 0 0 1 0-1l-.86-.67a1.15 1.15 0 0 1-.3-1.56l.64-1.1a1.15 1.15 0 0 1 1.61-.3l.9.61c.31-.17.64-.31.99-.42l.18-1.07ZM8 10.25a2.25 2.25 0 1 0 0-4.5 2.25 2.25 0 0 0 0 4.5Z"
              />
            </svg>
            <span class="top-btn-label">Settings</span>
          </button>
        </div>
      </div>

      <!-- Mobile full-width search bar -->
      <div class="mobile-search">
        <svg class="search-ico" viewBox="0 0 16 16" aria-hidden="true">
          <path
            fill="currentColor"
            d="M11.74 10.34a5.5 5.5 0 1 0-1.4 1.4l3.38 3.38a1 1 0 0 0 1.41-1.41l-3.39-3.37ZM7 11a4 4 0 1 1 0-8 4 4 0 0 1 0 8Z"
          />
        </svg>
        <input
          bind:this={mobileSearchInputEl}
          class="search-in"
          type="search"
          aria-label="Search files and folders"
          placeholder="Search files, folders, @email…"
          value={searchQuery}
          oninput={(e) => handleSearchInput((e.currentTarget as HTMLInputElement).value)}
          onkeydown={onSearchInputKeyDown}
        />
        {#if searchQuery}
          <button class="clear-q" onclick={() => handleSearchInput('')} aria-label="Clear search">✕</button>
        {/if}
      </div>

      <!-- Scrollable Account Filter & Expand Strip -->
      {#if accounts.length > 0}
        <div class="filter-strip">
          <button
            class="acc-chip"
            class:active={selectedAccountId === '' && navSection === 'files'}
            onclick={() => navigate({ section: 'files', accountId: '' })}
          >
            <span>All ({pool.managedFiles.toLocaleString()})</span>
          </button>

          {#each accounts as acc (acc.id)}
            <button
              class="acc-chip"
              class:active={selectedAccountId === acc.id}
              title={acc.email}
              onclick={() =>
                navigate({
                  section: 'files',
                  accountId: selectedAccountId === acc.id ? '' : acc.id,
                })}
            >
              <i style="background: {acc.color};"></i>
              <span class="chip-email">{acc.email}</span>
              {#if acc.syncing}
                <span class="chip-spinner" title={acc.syncStage || 'Syncing…'} aria-label="Syncing"></span>
              {/if}
            </button>
          {/each}

          {#if navSection === 'files' && expandedIds.size > 0 && !searchQuery.trim()}
            <button class="acc-chip subtle-chip" onclick={collapseAllFolders}>
              Collapse All
            </button>
          {/if}
        </div>
      {/if}
    </header>

    {#if syncingAccounts.length > 0}
      <div class="sync-status-strip" role="status" aria-live="polite">
        <div class="sync-left">
          <span class="sync-spinner" aria-hidden="true"></span>
          {#if syncingAccounts.length === 1}
            <i class="sync-dot" style="background: {syncingAccounts[0].color};"></i>
            <span>
              Syncing <strong>{syncingAccounts[0].email}</strong>
              {#if syncingAccounts[0].syncStage}
                — {syncingAccounts[0].syncStage}
              {/if}
            </span>
          {:else}
            <span>
              Syncing <strong>{syncingAccounts.length} Google Drives</strong>
              ({syncingAccounts.map((a) => a.email).join(', ')})
              {#if syncingAccounts[0].syncStage}
                — {syncingAccounts[0].syncStage}
              {/if}
            </span>
          {/if}
        </div>
        <button class="btn btn-sm btn-ghost" onclick={() => openSettings('drives')}>
          Details
        </button>
      </div>
    {/if}

    {#if legacyScopeAccounts.length > 0}
      <div class="reconnect-strip">
        <span>
          Tap <strong>Reconnect</strong> on {legacyScopeAccounts.map((a) => a.email).join(', ')} so existing Google Drive folders appear here.
        </span>
        <button class="btn btn-sm btn-primary" onclick={() => openSettings('drives')}>
          Reconnect
        </button>
      </div>
    {/if}

    <!-- Unified Virtualized File Tree & fzf Search View -->
    <FileTree
      bind:this={fileTreeRef}
      {accounts}
      {selectedAccountId}
      rootFolderId={currentFolderId}
      viewSection={navSection === 'trash' ? 'trash' : 'files'}
      {searchQuery}
      {expandedIds}
      refreshVersion={treeRefreshVersion}
      anySyncing={anyAccountSyncing}
      onToggleFolder={toggleFolder}
      onFocusFolder={(id) => navigate({ section: 'files', folderId: id, q: '' })}
      onSelectFile={openPreview}
      onUploadToFolder={(fid) => triggerUploadPicker(fid)}
      onRefresh={refreshWorkspace}
      onSyncDrives={syncAllDrives}
      onClearSearch={() => handleSearchInput('')}
      onOpenConnectDrive={() => openSettings('drives')}
      onNotifyCopied={() => showToast('ok', 'Google Drive link copied!')}
      onTotalsChange={(t) => {
        totalFolderCount = t.folderCount
        treeReportedActiveFiles = t.activeFiles
      }}
    />

    <!-- Responsive Single-Line Status & Navigation Footer -->
    <footer class="statusbar">
      <div
        class="status-left"
        title="{formatBytes(pool.usedBytes)} used of {pool.hasUnlimited ? 'Unlimited' : formatBytes(pool.totalBytes)} · {pool.managedFiles.toLocaleString()} files"
      >
        {#if !pool.hasUnlimited && pool.totalBytes > 0}
          <span class="quota-pill" aria-hidden="true">
            <span class="quota-fill" style="width: {poolUsagePct}%;"></span>
          </span>
        {/if}
        <span class="status-storage">
          <span class="storage-full">
            {formatBytes(pool.usedBytes)} used of {pool.hasUnlimited ? 'Unlimited' : formatBytes(pool.totalBytes)}
          </span>
          <span class="storage-compact">
            {formatBytes(pool.usedBytes)} / {pool.hasUnlimited ? '∞' : formatBytes(pool.totalBytes)}
          </span>
        </span>
        <span class="dot-sep">·</span>
        <span class="status-count">
          {pool.managedFiles.toLocaleString()} {pool.managedFiles === 1 ? 'file' : 'files'}
          {#if totalFolderCount > 0}
            <span class="folder-tally">
              in {totalFolderCount.toLocaleString()} {totalFolderCount === 1 ? 'folder' : 'folders'}
            </span>
          {/if}
        </span>
      </div>

      <div class="status-right">
        <button
          class="footer-btn"
          onclick={() => openSettings('sync')}
          title="Configure automatic Google Drive sync{appVersion ? ` (${appVersion})` : ''}"
        >
          <span class="footer-lbl-full">
            {isAdmin ? 'Sync & Updates' : 'Auto-Sync'}{isAdmin && appVersion ? ` (${appVersion})` : ''}
          </span>
          <span class="footer-lbl-compact">Sync</span>
        </button>
        <button
          class="footer-btn"
          class:active={navSection === 'trash'}
          onclick={() => navigate({ section: navSection === 'trash' ? 'files' : 'trash' })}
        >
          {navSection === 'trash' ? '← Files' : 'Trash'}
        </button>
        <button
          class="footer-btn"
          onclick={logout}
          title={username ? `Sign out (${username})` : 'Sign out'}
        >
          <span>Sign Out</span>
          {#if username}
            <span class="footer-user">({username})</span>
          {/if}
        </button>
      </div>
    </footer>
    {#if previewFile}
      <PreviewModal
        file={previewFile}
        onClose={closePreview}
        onNotifyCopied={() => showToast('ok', 'Google Drive link copied!')}
      />
    {/if}

    {#if activeSettingsTab !== null}
      <SettingsModal
        initialTab={activeSettingsTab}
        {accounts}
        {routingPolicy}
        {tailscale}
        {isAdmin}
        {username}
        {appVersion}
        onLogout={logout}
        onTabChange={(tab) => navigate({ settingsTab: tab }, { replace: true })}
        onClose={closeSettings}
        onRefreshAll={refreshWorkspace}
      />
    {/if}

    <UploadDrawer
      jobs={uploadJobs}
      collapsed={dockCollapsed}
      onToggleCollapse={() => (dockCollapsed = !dockCollapsed)}
      onClearCompleted={() => {
        uploadJobs = uploadJobs.filter((j) => j.status === 'uploading' || j.status === 'queued')
      }}
    />
  </div>
{/if}

<style>
  .center-screen {
    min-height: 100dvh;
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 20px;
  }

  .loader-tile {
    font-size: 15px;
    color: var(--ink-secondary);
  }

  .compact-auth {
    width: 100%;
    max-width: 380px;
    padding: 28px 24px;
    background: var(--bg-surface);
    border: 1px solid var(--border-strong);
    border-radius: var(--radius-lg);
    display: flex;
    flex-direction: column;
    gap: 14px;
  }

  .auth-brand {
    display: flex;
    align-items: center;
    gap: 10px;
  }
  .auth-brand h1 {
    font-size: 23px;
  }

  .auth-sub {
    margin: 0;
    font-size: 14px;
    color: var(--ink-secondary);
  }

  .auth-tabs {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 4px;
    padding: 4px;
    border-radius: 10px;
    background: #101311;
    border: 1px solid var(--border-subtle);
  }

  .auth-tab {
    height: 34px;
    border: 0;
    border-radius: 7px;
    background: transparent;
    color: var(--ink-secondary);
    font-size: 13.5px;
    font-weight: 600;
    cursor: pointer;
    transition: background 0.14s ease, color 0.14s ease;
  }

  .auth-tab:hover {
    color: var(--ink-primary);
  }

  .auth-tab.active {
    background: var(--bg-surface);
    color: var(--ink-primary);
    box-shadow: 0 1px 3px rgba(0, 0, 0, 0.35);
  }

  .auth-lbl {
    display: flex;
    flex-direction: column;
    gap: 5px;
    font-size: 13.5px;
    font-weight: 600;
  }

  .auth-submit {
    min-height: 44px;
    margin-top: 4px;
    font-size: 15px;
  }

  .auth-error {
    padding: 9px 12px;
    border-radius: 8px;
    background: rgba(226, 85, 85, 0.16);
    color: #ffbaba;
    font-size: 13.5px;
  }

  .google-signin-btn {
    min-height: 46px;
    margin-top: 4px;
    padding: 0 18px;
    border-radius: 10px;
    border: 1px solid rgba(255, 255, 255, 0.16);
    background: #f5f2eb;
    color: #151816;
    font-size: 15px;
    font-weight: 700;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    gap: 11px;
    cursor: pointer;
    transition: transform 0.1s ease, background 0.14s ease, opacity 0.14s ease;
  }
  .google-signin-btn:hover:not(:disabled) {
    background: #ffffff;
  }
  .google-signin-btn:active:not(:disabled) {
    transform: translateY(1px);
  }
  .google-signin-btn:disabled {
    opacity: 0.65;
    cursor: not-allowed;
  }

  .google-g {
    width: 19px;
    height: 19px;
    flex-shrink: 0;
  }

  .auth-footnote {
    margin: 2px 0 0;
    text-align: center;
    font-size: 12px;
    color: var(--ink-muted, var(--ink-secondary));
    opacity: 0.8;
  }

  .remote-login-box {
    padding: 12px;
    border-radius: 10px;
    background: #101311;
    border: 1px solid var(--border-subtle);
    display: flex;
    flex-direction: column;
    gap: 8px;
    font-size: 13px;
  }
  .remote-login-box p {
    margin: 0;
    color: var(--ink-secondary);
    line-height: 1.4;
  }
  .remote-login-row {
    display: flex;
    gap: 8px;
  }
  .remote-login-row .input {
    flex: 1;
    min-width: 0;
  }

  /* Dynamic viewport height handles iOS/Android browser bars cleanly */
  .app-frame {
    height: 100dvh;
    display: flex;
    flex-direction: column;
    overflow: hidden;
    background: var(--bg-canvas);
  }

  .topbar {
    background: #151917;
    border-bottom: 1px solid var(--border-subtle);
    padding: 10px 16px;
    padding-top: calc(10px + env(safe-area-inset-top, 0px));
    display: flex;
    flex-direction: column;
    gap: 8px;
    flex-shrink: 0;
  }

  .bar-primary {
    display: flex;
    align-items: center;
    gap: 12px;
    min-width: 0;
  }

  .brand-btn {
    background: none;
    border: 0;
    padding: 0;
    display: inline-flex;
    align-items: center;
    gap: 8px;
    cursor: pointer;
    font-family: var(--font-display);
    font-size: 18px;
    flex-shrink: 0;
    white-space: nowrap;
  }

  .brand-mark {
    width: 11px;
    height: 11px;
    border-radius: 3px;
    background: var(--accent-terra);
    display: inline-block;
    flex-shrink: 0;
  }

  .search-box {
    position: relative;
    flex: 1;
    max-width: 480px;
    min-width: 0;
  }

  .mobile-search {
    display: none;
    position: relative;
  }

  .search-ico {
    position: absolute;
    left: 11px;
    top: 50%;
    transform: translateY(-50%);
    width: 14px;
    height: 14px;
    color: var(--ink-muted);
    pointer-events: none;
  }

  .search-in {
    width: 100%;
    height: 36px;
    padding: 0 34px 0 33px;
    border-radius: 8px;
    border: 1px solid var(--border-strong);
    background: #0e110f;
    font-size: 14px;
    outline: none;
    transition: border-color 0.14s ease, box-shadow 0.14s ease;
  }
  .search-in:focus {
    border-color: var(--border-focus);
    box-shadow: 0 0 0 2px rgba(224, 122, 95, 0.18);
  }

  .clear-q {
    position: absolute;
    right: 4px;
    top: 50%;
    transform: translateY(-50%);
    width: 30px;
    height: 30px;
    background: none;
    border: 0;
    color: var(--ink-secondary);
    cursor: pointer;
    font-size: 14px;
  }

  .top-actions {
    margin-left: auto;
    display: flex;
    align-items: center;
    gap: 7px;
    flex-shrink: 0;
  }

  .act-svg {
    width: 14px;
    height: 14px;
    flex-shrink: 0;
  }

  .act-svg.spinning {
    animation: tessera-spin 0.85s linear infinite;
  }

  .route-select {
    height: 34px;
    padding: 0 9px;
    border-radius: 8px;
    border: 1px solid var(--border-subtle);
    background: #101311;
    font-size: 13px;
    color: var(--ink-primary);
    max-width: 210px;
    text-overflow: ellipsis;
  }

  .filter-strip {
    display: flex;
    align-items: center;
    gap: 6px;
    overflow-x: auto;
    overscroll-behavior-x: contain;
    padding-bottom: 1px;
    scrollbar-width: none;
  }
  .filter-strip::-webkit-scrollbar {
    display: none;
  }

  .acc-chip {
    height: 30px;
    padding: 0 11px;
    border-radius: 999px;
    border: 1px solid var(--border-subtle);
    background: #101311;
    color: var(--ink-secondary);
    font-size: 12.5px;
    font-weight: 500;
    display: inline-flex;
    align-items: center;
    gap: 6px;
    cursor: pointer;
    white-space: nowrap;
    flex-shrink: 0;
    max-width: 260px;
  }
  .acc-chip:hover {
    color: var(--ink-primary);
    border-color: var(--border-strong);
  }
  .acc-chip.active {
    background: rgba(242, 237, 226, 0.13);
    border-color: rgba(242, 237, 226, 0.4);
    color: var(--ink-primary);
    font-weight: 600;
  }
  .acc-chip.subtle-chip {
    margin-left: auto;
    background: transparent;
  }
  .acc-chip i {
    width: 8px;
    height: 8px;
    border-radius: 2.5px;
    display: inline-block;
    flex-shrink: 0;
  }
  .chip-email {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    min-width: 0;
  }

  .chip-spinner {
    width: 11px;
    height: 11px;
    border-radius: 50%;
    border: 1.8px solid rgba(60, 174, 163, 0.32);
    border-top-color: #63dfd3;
    animation: tessera-spin 0.8s linear infinite;
    display: inline-block;
  }

  .sync-status-strip {
    padding: 8px 16px;
    background: rgba(60, 174, 163, 0.12);
    border-bottom: 1px solid rgba(60, 174, 163, 0.34);
    color: #c7f3ee;
    font-size: 13.5px;
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 12px;
    flex-shrink: 0;
  }

  .sync-left {
    display: flex;
    align-items: center;
    gap: 9px;
    min-width: 0;
    flex-wrap: wrap;
  }
  .sync-left strong {
    color: #ffffff;
  }

  .sync-dot {
    width: 8px;
    height: 8px;
    border-radius: 2.5px;
    display: inline-block;
    flex-shrink: 0;
  }

  .sync-spinner {
    width: 14px;
    height: 14px;
    border-radius: 50%;
    border: 2px solid rgba(155, 232, 224, 0.28);
    border-top-color: #63dfd3;
    animation: tessera-spin 0.8s linear infinite;
    flex-shrink: 0;
  }

  @keyframes tessera-spin {
    to {
      transform: rotate(360deg);
    }
  }

  .reconnect-strip {
    padding: 10px 16px;
    background: rgba(230, 175, 46, 0.12);
    border-bottom: 1px solid rgba(230, 175, 46, 0.32);
    color: #f6df9d;
    font-size: 13.5px;
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 12px;
    flex-wrap: wrap;
    flex-shrink: 0;
  }

  .statusbar {
    min-height: 38px;
    padding: 5px 16px;
    padding-bottom: calc(5px + env(safe-area-inset-bottom, 0px));
    background: #141816;
    border-top: 1px solid var(--border-subtle);
    font-size: 12.5px;
    color: var(--ink-secondary);
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    flex-shrink: 0;
    min-width: 0;
  }

  .status-left {
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
    flex: 1;
    white-space: nowrap;
    overflow: hidden;
  }

  .quota-pill {
    width: 38px;
    height: 5px;
    border-radius: 999px;
    background: rgba(242, 237, 226, 0.1);
    overflow: hidden;
    flex-shrink: 0;
  }

  .quota-fill {
    display: block;
    height: 100%;
    border-radius: 999px;
    background: linear-gradient(90deg, var(--accent-verdigris), var(--accent-terra));
  }

  .status-storage,
  .status-count {
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .storage-compact,
  .footer-lbl-compact {
    display: none;
  }

  .status-right {
    display: flex;
    align-items: center;
    gap: 4px;
    flex-shrink: 0;
    white-space: nowrap;
  }

  .dot-sep {
    opacity: 0.45;
    flex-shrink: 0;
  }

  .footer-btn {
    background: none;
    border: 0;
    height: 28px;
    padding: 0 9px;
    border-radius: 6px;
    font: inherit;
    font-weight: 600;
    color: var(--ink-secondary);
    cursor: pointer;
    display: inline-flex;
    align-items: center;
    gap: 4px;
    white-space: nowrap;
  }
  .footer-btn:hover,
  .footer-btn.active {
    color: var(--ink-primary);
    background: rgba(255, 255, 255, 0.07);
  }

  .footer-user {
    max-width: 170px;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    color: var(--ink-muted);
    font-weight: 500;
  }

  .drop-overlay {
    position: fixed;
    inset: 0;
    z-index: 95;
    background: rgba(10, 12, 11, 0.84);
    border: 3px dashed var(--accent-terra);
    display: flex;
    align-items: center;
    justify-content: center;
    font-size: 17px;
    font-weight: 600;
    pointer-events: none;
  }

  .toast-banner {
    position: fixed;
    bottom: calc(48px + env(safe-area-inset-bottom, 0px));
    left: 50%;
    transform: translateX(-50%);
    z-index: 120;
    padding: 10px 16px;
    border-radius: 999px;
    background: #1f2e22;
    border: 1px solid rgba(132, 169, 140, 0.55);
    color: #dcf5e0;
    font-size: 13.5px;
    font-weight: 600;
    box-shadow: var(--shadow-panel);
    display: flex;
    align-items: center;
    gap: 10px;
    white-space: nowrap;
    max-width: calc(100vw - 24px);
  }
  .toast-banner.err {
    background: #301a1a;
    border-color: rgba(226, 85, 85, 0.55);
    color: #ffd0d0;
    border-radius: 10px;
    white-space: normal;
  }
  .toast-banner button {
    background: none;
    border: 0;
    padding: 2px 4px;
    cursor: pointer;
  }

  @media (max-width: 1040px) {
    .footer-user,
    .folder-tally {
      display: none;
    }
    .desktop-route-select {
      max-width: 150px;
    }
  }

  @media (max-width: 820px) {
    .center-screen {
      padding: 14px;
    }
    .compact-auth {
      padding: 22px 18px;
    }
    .topbar {
      padding: 8px 12px;
      padding-top: calc(8px + env(safe-area-inset-top, 0px));
      gap: 7px;
    }
    .desktop-search,
    .desktop-route-select {
      display: none;
    }
    .mobile-search {
      display: block;
    }
    .search-in {
      height: 38px;
      font-size: 16px;
    }
    .bar-primary {
      flex-wrap: nowrap;
      gap: 8px;
    }
    .brand-btn {
      font-size: 16.5px;
      gap: 7px;
    }
    .top-actions {
      flex-wrap: nowrap;
      gap: 6px;
    }
    .acc-chip {
      height: 31px;
      padding: 0 10px;
      font-size: 12.5px;
      max-width: 195px;
    }
    .acc-chip.subtle-chip {
      margin-left: 0;
    }
    .sync-status-strip,
    .reconnect-strip {
      padding: 7px 12px;
      font-size: 12.5px;
    }
    .statusbar {
      min-height: 40px;
      padding: 5px 10px;
      padding-bottom: calc(5px + env(safe-area-inset-bottom, 0px));
      gap: 6px;
      font-size: 11.5px;
    }
    .status-left {
      gap: 6px;
    }
    .quota-pill {
      width: 26px;
      height: 4px;
    }
    .storage-full,
    .footer-lbl-full {
      display: none;
    }
    .storage-compact,
    .footer-lbl-compact {
      display: inline;
    }
    .status-right {
      gap: 2px;
    }
    .footer-btn {
      height: 30px;
      padding: 0 7px;
      font-size: 11.5px;
    }
  }

  @media (max-width: 600px) {
    .top-btn-label {
      display: none;
    }
    .top-icon-pill {
      width: 36px;
      min-width: 36px;
      padding: 0;
    }
    .upload-top-btn {
      padding: 0 11px;
      gap: 5px;
    }
  }

  @media (max-width: 359px) {
    .quota-pill,
    .status-count,
    .dot-sep {
      display: none;
    }
  }
</style>
