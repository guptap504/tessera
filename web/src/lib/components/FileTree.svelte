<script lang="ts">
  import { onMount, untrack } from 'svelte'
  import { apiRequest, canPreviewInline, driveUrlForFile, driveUrlForFolder, formatBytes } from '../api'
  import { buildURL, isPlainLeftClick } from '../router'
  import type {
    DriveAccount,
    FileItem,
    FileSearchHit,
    FolderAccount,
    FolderItem,
    FolderSearchHit,
    SearchResponse,
    TreeLevelResponse,
  } from '../types'

  let {
    accounts,
    selectedAccountId,
    rootFolderId,
    viewSection,
    searchQuery,
    expandedIds,
    refreshVersion,
    anySyncing = false,
    onToggleFolder,
    onFocusFolder,
    onSelectFile,
    onUploadToFolder,
    onRefresh,
    onSyncDrives,
    onClearSearch,
    onOpenConnectDrive,
    onNotifyCopied,
    onTotalsChange,
  }: {
    accounts: DriveAccount[]
    selectedAccountId: string
    rootFolderId: string
    viewSection: 'files' | 'trash'
    searchQuery: string
    expandedIds: Set<string>
    refreshVersion: number
    anySyncing?: boolean
    onToggleFolder: (id: string) => void
    onFocusFolder: (id: string) => void
    onSelectFile: (file: FileItem) => void
    onUploadToFolder: (folderId: string | null) => void
    onRefresh: () => Promise<void>
    onSyncDrives?: () => void
    onClearSearch?: () => void
    onOpenConnectDrive: () => void
    onNotifyCopied?: () => void
    onTotalsChange?: (totals: { activeFiles: number; folderCount: number }) => void
  } = $props()

  type SortField = 'name' | 'account' | 'size' | 'date'
  let sortBy = $state<SortField>('name')
  let sortAsc = $state(true)

  let creatingUnderParent = $state<string | null | undefined>(undefined)
  let newFolderName = $state('')
  let actionErr = $state('')
  let copiedKey = $state('')

  // Tree level cache keyed by parentFolderId ("" for root, "__trash__" for trash)
  let levels = $state<Record<string, TreeLevelResponse>>({})
  let loadingLevels = $state<Record<string, boolean>>({})
  let initialTreeLoading = $state(true)

  // fzf search state
  let searchRes = $state<SearchResponse | null>(null)
  let searchLoading = $state(false)
  let loadingMoreSearch = $state(false)
  let activeHitIdx = $state(0)

  // Virtualized scroll viewport state
  let treeBodyEl = $state<HTMLDivElement | null>(null)
  let scrollTop = $state(0)
  let viewportHeight = $state(720)
  let isMobileViewport = $state(false)

  const DESKTOP_ROW_H = 40
  const MOBILE_ROW_H = 60
  const OVERSCAN_ROWS = 14

  let rowHeight = $derived(isMobileViewport ? MOBILE_ROW_H : DESKTOP_ROW_H)
  let trimmedQuery = $derived(searchQuery.trim())
  let isSearching = $derived(trimmedQuery.length > 0)

  onMount(() => {
    const mq = window.matchMedia('(max-width: 720px)')
    isMobileViewport = mq.matches
    const onMq = (ev: MediaQueryListEvent) => {
      isMobileViewport = ev.matches
    }
    mq.addEventListener('change', onMq)
    return () => mq.removeEventListener('change', onMq)
  })

  // Non-reactive bookkeeping for in-flight request ownership and level query signatures
  const activeReqTokens = new Map<string, symbol>()
  const attemptedContext = new Map<string, string>()
  let lastFilterSig = ''

  function levelKeyFor(parentId: string, section: 'files' | 'trash'): string {
    return section === 'trash' ? '__trash__' : parentId
  }

  function levelContextSig(
    section: 'files' | 'trash',
    accId: string,
    sBy: SortField,
    sAsc: boolean,
    ver: number
  ): string {
    return `${section}|${accId}|${sBy}|${sAsc}|${ver}`
  }

  async function fetchLevel(
    parentId: string,
    section: 'files' | 'trash',
    accId: string,
    sBy: SortField,
    sAsc: boolean,
    offset = 0,
    append = false,
    signal?: AbortSignal,
    contextSig?: string
  ) {
    const key = levelKeyFor(parentId, section)
    const reqToken = Symbol()
    activeReqTokens.set(key, reqToken)
    if (contextSig) {
      attemptedContext.set(key, contextSig)
    }

    untrack(() => {
      loadingLevels = { ...loadingLevels, [key]: true }
    })

    let succeeded = false
    try {
      const params = new URLSearchParams()
      if (section === 'trash') {
        params.set('trashed', '1')
      } else if (parentId) {
        params.set('parentId', parentId)
      }
      if (accId) params.set('accountId', accId)
      params.set('sortBy', sBy)
      params.set('sortDir', sAsc ? 'asc' : 'desc')
      params.set('offset', String(offset))
      params.set('limit', '200')

      const res = await apiRequest<TreeLevelResponse>(`/api/tree?${params.toString()}`, { signal })
      if (signal?.aborted || activeReqTokens.get(key) !== reqToken) return

      untrack(() => {
        if (append && levels[key]) {
          const prev = levels[key]
          levels = {
            ...levels,
            [key]: {
              ...res,
              folders: prev.folders,
              files: [...prev.files, ...res.files],
            },
          }
        } else {
          levels = { ...levels, [key]: res }
        }
      })
      succeeded = true
      onTotalsChange?.({
        activeFiles: res.totalActiveFiles,
        folderCount: res.totalFolderCount,
      })
    } catch (err: any) {
      if (err?.name === 'AbortError' || signal?.aborted) return
      actionErr = err.message || 'Failed to load files'
    } finally {
      if (activeReqTokens.get(key) === reqToken) {
        activeReqTokens.delete(key)
        if (!succeeded && signal?.aborted) {
          attemptedContext.delete(key)
        }
        untrack(() => {
          const next = { ...loadingLevels }
          delete next[key]
          loadingLevels = next
        })
      }
      if (!signal?.aborted) {
        initialTreeLoading = false
      }
    }
  }

  // Reload active tree levels when filters/sort/refreshVersion change (while not searching)
  $effect(() => {
    const searching = isSearching
    const section = viewSection
    const accId = selectedAccountId
    const rootId = rootFolderId
    const sBy = sortBy
    const sAsc = sortAsc
    const ver = refreshVersion

    if (searching) return

    const ctrl = new AbortController()
    const startParent = section === 'files' ? rootId : ''
    const startKey = levelKeyFor(startParent, section)
    const contextSig = levelContextSig(section, accId, sBy, sAsc, ver)
    const filterSig = `${accId}|${sBy}|${sAsc}|${ver}`

    untrack(() => {
      // Prune stale collapsed folder caches when account filter, sort, or refreshVersion changes
      if (lastFilterSig && lastFilterSig !== filterSig) {
        const keep = new Set<string>([startKey])
        if (section === 'files') {
          for (const fid of expandedIds) keep.add(fid)
        }
        const nextLevels: Record<string, TreeLevelResponse> = {}
        let pruned = false
        for (const [k, v] of Object.entries(levels)) {
          if (keep.has(k)) {
            nextLevels[k] = v
          } else {
            pruned = true
          }
        }
        if (pruned) {
          levels = nextLevels
        }
      }
      lastFilterSig = filterSig

      void fetchLevel(startParent, section, accId, sBy, sAsc, 0, false, ctrl.signal, contextSig)

      if (section === 'files' && expandedIds.size > 0) {
        let refreshed = 0
        for (const fid of expandedIds) {
          if (fid === startParent) continue
          if (refreshed >= 25) break
          refreshed++
          void fetchLevel(fid, 'files', accId, sBy, sAsc, 0, false, ctrl.signal, contextSig)
        }
      }
    })

    return () => ctrl.abort()
  })

  // Lazily fetch newly expanded folders on demand
  $effect(() => {
    if (isSearching || viewSection !== 'files') return
    const expanded = expandedIds
    const accId = selectedAccountId
    const rootId = rootFolderId
    const sBy = sortBy
    const sAsc = sortAsc
    const ver = refreshVersion
    const contextSig = levelContextSig('files', accId, sBy, sAsc, ver)

    // Subscribe to expandedIds membership changes without subscribing to levels/loadingLevels
    const expandedList = Array.from(expanded)

    untrack(() => {
      for (const key of Array.from(attemptedContext.keys())) {
        if (key !== '' && key !== '__trash__' && key !== rootId && !expanded.has(key) && !levels[key]) {
          attemptedContext.delete(key)
        }
      }

      for (const fid of expandedList) {
        if (fid === rootId) continue
        if (attemptedContext.get(fid) !== contextSig && !loadingLevels[fid]) {
          void fetchLevel(fid, 'files', accId, sBy, sAsc, 0, false, undefined, contextSig)
        }
      }
    })
  })

  // Reset scroll position when switching section, focused folder, or account filter
  let lastScopeKey = ''
  $effect(() => {
    const scopeKey = `${viewSection}|${rootFolderId}|${selectedAccountId}`
    if (lastScopeKey && lastScopeKey !== scopeKey) {
      untrack(() => {
        scrollTop = 0
        if (treeBodyEl) treeBodyEl.scrollTop = 0
      })
    }
    lastScopeKey = scopeKey
  })

  // Ensure breadcrumbs are populated when opening a bookmarked scoped search URL (/folders/<id>?q=...) directly
  $effect(() => {
    if (!isSearching || viewSection !== 'files' || !rootFolderId) return
    const rootId = rootFolderId
    const accId = selectedAccountId
    const sBy = sortBy
    const sAsc = sortAsc
    const ver = refreshVersion
    const contextSig = levelContextSig('files', accId, sBy, sAsc, ver)

    const ctrl = new AbortController()
    untrack(() => {
      if (!levels[rootId] && !loadingLevels[rootId] && attemptedContext.get(rootId) !== contextSig) {
        void fetchLevel(rootId, 'files', accId, sBy, sAsc, 0, false, ctrl.signal, contextSig)
      }
    })
    return () => ctrl.abort()
  })

  // Debounced, abortable multi-core fzf search
  $effect(() => {
    const q = trimmedQuery
    const accId = selectedAccountId
    const rootId = rootFolderId
    const section = viewSection
    const _ver = refreshVersion

    if (!q) {
      searchRes = null
      searchLoading = false
      activeHitIdx = 0
      return
    }

    const ctrl = new AbortController()
    searchLoading = true

    const timer = setTimeout(async () => {
      try {
        const params = new URLSearchParams()
        params.set('q', q)
        if (accId) params.set('accountId', accId)
        if (section === 'trash') {
          params.set('trashed', '1')
        } else if (rootId) {
          params.set('folderId', rootId)
        }
        params.set('limit', '200')

        const res = await apiRequest<SearchResponse>(`/api/search?${params.toString()}`, {
          signal: ctrl.signal,
        })
        if (ctrl.signal.aborted) return
        searchRes = res
        activeHitIdx = 0
        scrollTop = 0
        if (treeBodyEl) treeBodyEl.scrollTop = 0
      } catch (err: any) {
        if (err?.name === 'AbortError') return
        actionErr = err.message || 'Search failed'
      } finally {
        if (!ctrl.signal.aborted) {
          searchLoading = false
        }
      }
    }, 35)

    return () => {
      clearTimeout(timer)
      ctrl.abort()
    }
  })

  async function loadMoreSearch() {
    if (!searchRes || !searchRes.hasMoreFiles || loadingMoreSearch) return
    loadingMoreSearch = true
    try {
      const params = new URLSearchParams()
      params.set('q', trimmedQuery)
      if (selectedAccountId) params.set('accountId', selectedAccountId)
      if (viewSection === 'trash') {
        params.set('trashed', '1')
      } else if (rootFolderId) {
        params.set('folderId', rootFolderId)
      }
      params.set('offset', String(searchRes.nextOffset))
      params.set('limit', '200')

      const more = await apiRequest<SearchResponse>(`/api/search?${params.toString()}`)
      if (searchRes && more.query === searchRes.query) {
        searchRes = {
          ...more,
          folders: searchRes.folders,
          files: [...searchRes.files, ...more.files],
        }
      }
    } catch (err: any) {
      actionErr = err.message || 'Could not load more matches'
    } finally {
      loadingMoreSearch = false
    }
  }

  function toggleSort(field: SortField) {
    if (sortBy === field) {
      sortAsc = !sortAsc
    } else {
      sortBy = field
      sortAsc = field === 'name' || field === 'account'
    }
  }

  function friendlyDate(iso: string): string {
    if (!iso) return '—'
    try {
      return new Intl.DateTimeFormat('en', {
        month: 'short',
        day: 'numeric',
        year: 'numeric',
      }).format(new Date(iso))
    } catch {
      return iso.slice(0, 10)
    }
  }

  async function copyLink(e: MouseEvent, key: string, url: string) {
    e.stopPropagation()
    e.preventDefault()
    if (!url) return
    try {
      await navigator.clipboard.writeText(url)
      copiedKey = key
      onNotifyCopied?.()
      setTimeout(() => {
        if (copiedKey === key) copiedKey = ''
      }, 1800)
    } catch {
      actionErr = 'Could not copy link automatically.'
    }
  }

  interface TextSegment {
    text: string
    hit: boolean
  }

  function splitHighlighted(text: string, positions?: number[]): TextSegment[] {
    if (!text) return []
    if (!positions || positions.length === 0) return [{ text, hit: false }]
    const hitSet = new Set(positions)
    const out: TextSegment[] = []
    let buf = ''
    let currHit = hitSet.has(0)
    for (let i = 0; i < text.length; i++) {
      const h = hitSet.has(i)
      if (h !== currHit && buf) {
        out.push({ text: buf, hit: currHit })
        buf = ''
      }
      currHit = h
      buf += text[i]
    }
    if (buf) out.push({ text: buf, hit: currHit })
    return out
  }

  function resolveFolderAccounts(fo: FolderItem): FolderAccount[] {
    if (fo.accounts && fo.accounts.length > 0) return fo.accounts
    if (!fo.accountIds || fo.accountIds.length === 0) return []
    const out: FolderAccount[] = []
    for (const aid of fo.accountIds) {
      const found = accounts.find((a) => a.id === aid)
      if (found) {
        out.push({ id: found.id, email: found.email, alias: found.alias, color: found.color })
      }
    }
    return out
  }

  interface TreeRow {
    key: string
    kind: 'folder' | 'file' | 'loading' | 'load-more' | 'search-more'
    depth: number
    folder?: FolderItem
    folderAccounts?: FolderAccount[]
    folderTotalFiles?: number
    folderTotalBytes?: number
    folderPath?: string
    expanded?: boolean
    file?: FileItem
    namePositions?: number[]
    pathPositions?: number[]
    parentId?: string
    shownCount?: number
    totalCount?: number
    nextOffset?: number
    hitIndex?: number
  }

  let viewModel = $derived.by(() => {
    if (isSearching) {
      const rows: TreeRow[] = []
      if (!searchRes) {
        return { rows, breadcrumbs: [] as FolderItem[], hitRows: [] as TreeRow[] }
      }

      let hitCounter = 0
      for (const fh of searchRes.folders) {
        const fo = fh.folder
        const parentSlash = fh.fullPath.lastIndexOf('/')
        const parentDir = parentSlash > 0 ? fh.fullPath.slice(0, parentSlash) : ''
        const row: TreeRow = {
          key: `sfolder:${fo.id}`,
          kind: 'folder',
          depth: 0,
          folder: fo,
          folderAccounts: resolveFolderAccounts(fo),
          folderTotalFiles: fo.totalFiles ?? fo.fileCount ?? 0,
          folderTotalBytes: fo.totalBytes ?? 0,
          folderPath: parentDir,
          expanded: false,
          namePositions: fh.namePositions,
          hitIndex: hitCounter++,
        }
        rows.push(row)
      }

      const fileHits: FileSearchHit[] = [...searchRes.files]
      for (const h of fileHits) {
        const row: TreeRow = {
          key: `sfile:${h.file.id}`,
          kind: 'file',
          depth: 0,
          file: h.file,
          folderPath: h.folderPath,
          namePositions: h.namePositions,
          pathPositions: h.pathPositions,
          hitIndex: hitCounter++,
        }
        rows.push(row)
      }

      const hitRows = rows.filter((r) => r.hitIndex !== undefined)
      if (searchRes.hasMoreFiles) {
        rows.push({
          key: `search-more:${searchRes.nextOffset}`,
          kind: 'search-more',
          depth: 0,
          shownCount: searchRes.files.length,
          totalCount: searchRes.totalFileMatches,
          nextOffset: searchRes.nextOffset,
        })
      }

      const rootLvl = levels[rootFolderId || '']
      return {
        rows,
        breadcrumbs: rootLvl?.breadcrumbs || [],
        hitRows,
      }
    }

    // --- Tree Browse Mode ---
    if (viewSection === 'trash') {
      const trLvl = levels['__trash__']
      const rows: TreeRow[] = []
      if (trLvl) {
        for (const f of trLvl.files) {
          rows.push({
            key: `file:${f.id}`,
            kind: 'file',
            depth: 0,
            file: f,
          })
        }
        if (trLvl.hasMoreFiles) {
          rows.push({
            key: `more:__trash__:${trLvl.nextOffset}`,
            kind: 'load-more',
            depth: 0,
            parentId: '',
            shownCount: trLvl.files.length,
            totalCount: trLvl.totalDirectFiles,
            nextOffset: trLvl.nextOffset,
          })
        }
      }
      return { rows, breadcrumbs: [] as FolderItem[], hitRows: [] as TreeRow[] }
    }

    const startKey = rootFolderId || ''
    const rootLevel = levels[startKey]
    const breadcrumbs = rootLevel?.breadcrumbs || []
    const rows: TreeRow[] = []
    const walkGuard = new Set<string>()

    function emitLevel(parentId: string, depth: number) {
      const lvl = levels[parentId]
      if (!lvl) {
        if (loadingLevels[parentId] && depth > 0) {
          rows.push({
            key: `loading:${parentId}`,
            kind: 'loading',
            depth,
          })
        }
        return
      }

      for (const fo of lvl.folders) {
        if (walkGuard.has(fo.id)) continue
        walkGuard.add(fo.id)
        const isOpen = expandedIds.has(fo.id)
        rows.push({
          key: `folder:${fo.id}`,
          kind: 'folder',
          depth,
          folder: fo,
          folderAccounts: resolveFolderAccounts(fo),
          folderTotalFiles: fo.totalFiles ?? fo.fileCount ?? 0,
          folderTotalBytes: fo.totalBytes ?? 0,
          expanded: isOpen,
        })
        if (isOpen) {
          emitLevel(fo.id, depth + 1)
        }
      }

      for (const f of lvl.files) {
        rows.push({
          key: `file:${f.id}`,
          kind: 'file',
          depth,
          file: f,
        })
      }

      if (lvl.hasMoreFiles) {
        rows.push({
          key: `more:${parentId}:${lvl.nextOffset}`,
          kind: 'load-more',
          depth,
          parentId,
          shownCount: lvl.files.length,
          totalCount: lvl.totalDirectFiles,
          nextOffset: lvl.nextOffset,
        })
      }
    }

    emitLevel(startKey, 0)
    return { rows, breadcrumbs, hitRows: [] as TreeRow[] }
  })

  // Virtualized window slice calculation
  let virtualWindow = $derived.by(() => {
    const total = viewModel.rows.length
    if (total === 0) {
      return { rows: [] as TreeRow[], topPad: 0, bottomPad: 0 }
    }
    const rh = rowHeight
    const visibleCount = Math.ceil(Math.max(viewportHeight, 400) / rh) + OVERSCAN_ROWS * 2
    const maxStart = Math.max(0, total - visibleCount)
    const startIdx = Math.min(maxStart, Math.max(0, Math.floor(scrollTop / rh) - OVERSCAN_ROWS))
    const endIdx = Math.min(total, startIdx + visibleCount)
    return {
      rows: viewModel.rows.slice(startIdx, endIdx),
      topPad: startIdx * rh,
      bottomPad: Math.max(0, (total - endIdx) * rh),
    }
  })

  // Exported keyboard handler so the search input in App.svelte can navigate fzf results with Up/Down/Enter
  export function handleSearchKeyDown(e: KeyboardEvent): boolean {
    if (!isSearching || viewModel.hitRows.length === 0) return false
    if (e.key === 'ArrowDown') {
      e.preventDefault()
      activeHitIdx = Math.min(viewModel.hitRows.length - 1, activeHitIdx + 1)
      scrollHitIntoView(activeHitIdx)
      return true
    }
    if (e.key === 'ArrowUp') {
      e.preventDefault()
      activeHitIdx = Math.max(0, activeHitIdx - 1)
      scrollHitIntoView(activeHitIdx)
      return true
    }
    if (e.key === 'Enter') {
      const target = viewModel.hitRows[activeHitIdx]
      if (!target) return false
      e.preventDefault()
      if (target.kind === 'folder' && target.folder) {
        onFocusFolder(target.folder.id)
      } else if (target.kind === 'file' && target.file) {
        if (canPreviewInline(target.file)) {
          onSelectFile(target.file)
        } else {
          const url = driveUrlForFile(target.file)
          if (url) window.open(url, '_blank', 'noopener,noreferrer')
        }
      }
      return true
    }
    return false
  }

  function scrollHitIntoView(hitIdx: number) {
    if (!treeBodyEl) return
    const rh = rowHeight
    const rowTop = hitIdx * rh
    const rowBottom = rowTop + rh
    if (rowTop < treeBodyEl.scrollTop) {
      treeBodyEl.scrollTop = rowTop
      scrollTop = rowTop
    } else if (rowBottom > treeBodyEl.scrollTop + viewportHeight) {
      const next = Math.max(0, rowBottom - viewportHeight)
      treeBodyEl.scrollTop = next
      scrollTop = next
    }
  }

  function previewHrefForFile(fileId: string): string {
    return buildURL({
      section: viewSection,
      folderId: viewSection === 'files' ? rootFolderId : '',
      accountId: selectedAccountId,
      kind: '',
      q: searchQuery,
      previewId: fileId,
      settingsTab: null,
    })
  }

  async function submitNewFolder(e: Event) {
    e.preventDefault()
    if (!newFolderName.trim()) return
    actionErr = ''
    try {
      await apiRequest('/api/folders', {
        method: 'POST',
        body: JSON.stringify({
          name: newFolderName.trim(),
          parentId: creatingUnderParent || null,
        }),
      })
      newFolderName = ''
      creatingUnderParent = undefined
      await onRefresh()
    } catch (err: any) {
      actionErr = err.message
    }
  }

  async function trashFile(e: MouseEvent, f: FileItem) {
    e.stopPropagation()
    if (!confirm(`Move "${f.name}" to Trash?`)) return
    actionErr = ''
    try {
      await apiRequest(`/api/files/${f.id}/trash`, { method: 'POST' })
      await onRefresh()
    } catch (err: any) {
      actionErr = err.message
    }
  }

  async function restoreFile(e: MouseEvent, f: FileItem) {
    e.stopPropagation()
    actionErr = ''
    try {
      await apiRequest(`/api/files/${f.id}/restore`, { method: 'POST' })
      await onRefresh()
    } catch (err: any) {
      actionErr = err.message
    }
  }

  async function purgeFile(e: MouseEvent, f: FileItem) {
    e.stopPropagation()
    if (!confirm(`Permanently delete "${f.name}" from Google Drive?`)) return
    actionErr = ''
    try {
      await apiRequest(`/api/files/${f.id}`, { method: 'DELETE' })
      await onRefresh()
    } catch (err: any) {
      actionErr = err.message
    }
  }
</script>

<div class="tree-container">
  {#if actionErr}
    <div class="inline-err">
      <span>{actionErr}</span>
      <button onclick={() => (actionErr = '')} aria-label="Dismiss">✕</button>
    </div>
  {/if}

  {#if rootFolderId && viewModel.breadcrumbs.length > 0 && viewSection === 'files'}
    <div class="scope-bar">
      <button class="path-link" onclick={() => onFocusFolder('')}>All Files</button>
      {#each viewModel.breadcrumbs as bc (bc.id)}
        <span class="sep">/</span>
        <button
          class="path-link"
          class:active={bc.id === rootFolderId}
          onclick={() => onFocusFolder(bc.id)}
        >
          {bc.name}
        </button>
      {/each}
      <button class="unscope-btn" onclick={() => onFocusFolder('')}>Show All</button>
    </div>
  {/if}

  {#if creatingUnderParent !== undefined}
    <form class="inline-folder-form" onsubmit={submitNewFolder}>
      <span>New folder:</span>
      <!-- svelte-ignore a11y_autofocus -->
      <input
        class="input compact-in"
        placeholder="Folder name"
        bind:value={newFolderName}
        autofocus
        required
      />
      <button type="submit" class="btn btn-sm btn-primary">Create</button>
      <button type="button" class="btn btn-sm btn-ghost" onclick={() => (creatingUnderParent = undefined)}>
        Cancel
      </button>
    </form>
  {/if}

  <!-- Desktop Column Header -->
  <div class="tree-head">
    <div class="col-name">
      {#if isSearching}
        <span class="fzf-col-label">Best Match (fzf)</span>
      {:else}
        <button class="sort-btn" onclick={() => toggleSort('name')}>
          Name {sortBy === 'name' ? (sortAsc ? '↑' : '↓') : ''}
        </button>
      {/if}
      {#if viewSection === 'files' && !isSearching}
        <button
          class="new-folder-pill"
          onclick={() => (creatingUnderParent = rootFolderId || null)}
        >
          + New Folder
        </button>
      {/if}
    </div>
    <button class="col-acc sort-btn" onclick={() => toggleSort('account')} disabled={isSearching}>
      Google Account {!isSearching && sortBy === 'account' ? (sortAsc ? '↑' : '↓') : ''}
    </button>
    <button class="col-size sort-btn right" onclick={() => toggleSort('size')} disabled={isSearching}>
      Size {!isSearching && sortBy === 'size' ? (sortAsc ? '↑' : '↓') : ''}
    </button>
    <button class="col-date sort-btn right" onclick={() => toggleSort('date')} disabled={isSearching}>
      Date {!isSearching && sortBy === 'date' ? (sortAsc ? '↑' : '↓') : ''}
    </button>
    <div class="col-act right">Links</div>
  </div>

  <!-- Mobile Sort & New Folder Strip -->
  {#if !isSearching && accounts.length > 0}
    <div class="mobile-tree-bar">
      <div class="mobile-sort-group">
        <label class="sr-only" for="mobile-sort-select">Sort files by</label>
        <select
          id="mobile-sort-select"
          class="mobile-sort-select"
          value={sortBy}
          onchange={(e) => {
            const next = (e.currentTarget as HTMLSelectElement).value as SortField
            sortBy = next
            sortAsc = next === 'name' || next === 'account'
          }}
        >
          <option value="name">Sort: Name</option>
          <option value="date">Sort: Date</option>
          <option value="size">Sort: Size</option>
          <option value="account">Sort: Account</option>
        </select>
        <button
          type="button"
          class="mobile-sort-dir"
          onclick={() => (sortAsc = !sortAsc)}
          aria-label={sortAsc ? 'Ascending order (tap for descending)' : 'Descending order (tap for ascending)'}
        >
          {sortAsc ? '↑ Asc' : '↓ Desc'}
        </button>
      </div>

      {#if viewSection === 'files'}
        <button
          type="button"
          class="new-folder-pill mobile-folder-pill"
          onclick={() => (creatingUnderParent = rootFolderId || null)}
        >
          + Folder
        </button>
      {/if}
    </div>
  {/if}

  {#if isSearching && searchRes}
    <div class="fzf-meta-strip">
      <div class="fzf-counts">
        <strong>{searchRes.totalFileMatches.toLocaleString()}</strong>
        {searchRes.totalFileMatches === 1 ? 'file' : 'files'}
        {#if searchRes.totalFolderHits > 0}
          <span>· <strong>{searchRes.totalFolderHits.toLocaleString()}</strong> {searchRes.totalFolderHits === 1 ? 'folder' : 'folders'}</span>
        {/if}
        <span class="mono fzf-ms">· {searchRes.tookMs.toFixed(1)} ms</span>
        {#if searchLoading}
          <span class="fzf-updating">updating…</span>
        {/if}
      </div>
      <div class="fzf-syntax-hint mono desktop-only-inline">
        fzf: 'exact · ^prefix · .pdf$ · !exclude · a | b
      </div>
    </div>
  {/if}

  <!-- Virtualized Tree Body -->
  <div
    class="tree-body"
    bind:this={treeBodyEl}
    bind:clientHeight={viewportHeight}
    onscroll={(e) => {
      scrollTop = (e.currentTarget as HTMLDivElement).scrollTop
    }}
  >
    {#if initialTreeLoading && !isSearching && Object.keys(levels).length === 0}
      <div class="tree-empty">
        <p>Loading your files…</p>
      </div>
    {:else if accounts.length === 0}
      <div class="tree-empty">
        <div class="empty-card">
          <h3>No Google accounts connected yet</h3>
          <p>Connect your Google Drive accounts to browse and search every file in one unified view.</p>
          <div class="empty-actions">
            <button class="btn btn-primary" onclick={onOpenConnectDrive}>+ Add Google Account</button>
          </div>
        </div>
      </div>
    {:else if isSearching && searchLoading && !searchRes}
      <div class="tree-empty">
        <p>Searching…</p>
      </div>
    {:else if viewModel.rows.length === 0}
      <div class="tree-empty">
        <div class="empty-card">
          {#if isSearching}
            <h3>No matches found</h3>
            <p>Nothing matched <strong>"{searchQuery}"</strong> in this view.</p>
            {#if onClearSearch}
              <div class="empty-actions">
                <button class="btn btn-sm" onclick={onClearSearch}>Clear Search</button>
              </div>
            {/if}
          {:else if viewSection === 'trash'}
            <h3>Trash is empty</h3>
            <p>Files you move to Trash will appear here until restored or permanently deleted.</p>
          {:else if anySyncing}
            <h3>Syncing Google Drive…</h3>
            <p>Your folders and files are being indexed right now and will appear here automatically.</p>
          {:else}
            <h3>No files in this view yet</h3>
            <p>
              Tap <strong>Refresh</strong> to sync metadata from Google Drive, or <strong>Upload</strong> to add a file directly.
            </p>
            <div class="empty-actions">
              <button class="btn btn-sm btn-primary" onclick={() => onUploadToFolder(rootFolderId || null)}>
                + Upload File
              </button>
              <button class="btn btn-sm" onclick={() => (onSyncDrives ? onSyncDrives() : void onRefresh())}>
                ↻ Refresh Drives
              </button>
            </div>
          {/if}
        </div>
      </div>
    {:else}
      <div
        class="virtual-spacer"
        style="padding-top: {virtualWindow.topPad}px; padding-bottom: {virtualWindow.bottomPad}px;"
      >
        {#each virtualWindow.rows as row (row.key)}
          {#if row.kind === 'loading'}
            <div class="tree-row aux-row" style="--depth: {row.depth};">
              <div class="row-main muted">
                <span class="chevron-spacer"></span>
                <span>Loading folder…</span>
              </div>
            </div>

          {:else if row.kind === 'load-more'}
            <div class="tree-row aux-row" style="--depth: {row.depth};">
              <button
                class="load-more-btn"
                style="margin-left: calc(var(--depth, 0) * 18px);"
                onclick={() =>
                  fetchLevel(
                    row.parentId || '',
                    viewSection,
                    selectedAccountId,
                    sortBy,
                    sortAsc,
                    row.nextOffset || 0,
                    true
                  )}
              >
                Show more files ({(row.shownCount || 0).toLocaleString()} of {(row.totalCount || 0).toLocaleString()} shown)
              </button>
            </div>

          {:else if row.kind === 'search-more'}
            <div class="tree-row aux-row">
              <button class="load-more-btn" onclick={loadMoreSearch} disabled={loadingMoreSearch}>
                {loadingMoreSearch
                  ? 'Loading more matches…'
                  : `Show more matches (${(row.shownCount || 0).toLocaleString()} of ${(row.totalCount || 0).toLocaleString()} shown)`}
              </button>
            </div>

          {:else if row.kind === 'folder' && row.folder}
            {@const fo = row.folder}
            {@const folderAccs = row.folderAccounts || []}
            {@const totFiles = row.folderTotalFiles || 0}
            {@const totBytes = row.folderTotalBytes || 0}
            {@const folderLink = driveUrlForFolder(fo)}
            <div
              class="tree-row folder-row"
              class:kbd-selected={isSearching && row.hitIndex === activeHitIdx}
              style="--depth: {row.depth};"
            >
              <button
                class="row-main"
                onclick={() => {
                  if (isSearching) {
                    onFocusFolder(fo.id)
                  } else {
                    onToggleFolder(fo.id)
                  }
                }}
                aria-expanded={isSearching ? undefined : row.expanded}
              >
                {#if !isSearching}
                  <span class="chevron">{row.expanded ? '▾' : '▸'}</span>
                {:else}
                  <span class="chevron">↳</span>
                {/if}
                <svg class="ico folder-ico" viewBox="0 0 16 16" aria-hidden="true">
                  <path
                    fill="currentColor"
                    d="M1.75 2.5A1.25 1.25 0 0 0 .5 3.75v8.5c0 .69.56 1.25 1.25 1.25h12.5c.69 0 1.25-.56 1.25-1.25v-7c0-.69-.56-1.25-1.25-1.25H7.62L6.15 2.78A.75.75 0 0 0 5.6 2.5H1.75Z"
                  />
                </svg>
                <div class="text-stack">
                  <div class="primary-line">
                    {#if row.folderPath}
                      <span class="path-prefix">{row.folderPath}/</span>
                    {/if}
                    <span class="folder-name">
                      {#each splitHighlighted(fo.name, row.namePositions) as seg}
                        {#if seg.hit}<mark class="fzf-hl">{seg.text}</mark>{:else}{seg.text}{/if}
                      {/each}
                    </span>
                    <span class="folder-count">{totFiles.toLocaleString()}</span>
                  </div>
                  <!-- Mobile subtitle: Account + Size -->
                  <div class="mobile-sub">
                    {#if folderAccs.length > 0}
                      <span class="sub-acc">
                        <i class="acc-dot" style="background: {folderAccs[0].color};"></i>
                        <span class="sub-acc-email">
                          {folderAccs[0].email}{folderAccs.length > 1 ? ` +${folderAccs.length - 1}` : ''}
                        </span>
                      </span>
                    {/if}
                    {#if totBytes > 0}
                      <span class="sub-size">· {formatBytes(totBytes)}</span>
                    {/if}
                  </div>
                </div>
              </button>

              <!-- Desktop Account Column -->
              <div
                class="col-acc desktop-only"
                title={folderAccs.map((a) => `${a.alias} (${a.email})`).join(', ')}
              >
                {#if folderAccs.length === 1}
                  <i class="acc-dot" style="background: {folderAccs[0].color};"></i>
                  <span class="acc-text">{folderAccs[0].email}</span>
                {:else if folderAccs.length > 1}
                  <span class="multi-acc-dots">
                    {#each folderAccs as acc (acc.id)}
                      <i class="acc-dot" style="background: {acc.color};"></i>
                    {/each}
                  </span>
                  <span class="acc-text">{folderAccs[0].email}</span>
                  <span class="acc-more-badge">+{folderAccs.length - 1}</span>
                {:else}
                  <span class="muted">—</span>
                {/if}
              </div>

              <div class="col-size mono right muted desktop-only">
                {totBytes > 0 ? formatBytes(totBytes) : '—'}
              </div>
              <div class="col-date right muted desktop-only">{friendlyDate(fo.updatedAt)}</div>

              <div class="col-act">
                {#if folderLink}
                  <button
                    class="act-btn"
                    class:copied={copiedKey === `folder:${fo.id}`}
                    onclick={(e) => copyLink(e, `folder:${fo.id}`, folderLink)}
                    title="Copy Google Drive folder link"
                    aria-label="Copy folder link"
                  >
                    {copiedKey === `folder:${fo.id}` ? '✓' : 'Copy'}
                  </button>
                  <a
                    class="act-btn icon-only desktop-only-inline"
                    href={folderLink}
                    target="_blank"
                    rel="noopener noreferrer"
                    title="Open folder in Google Drive"
                    aria-label="Open folder in Google Drive"
                  >
                    ↗
                  </a>
                {/if}
                <button
                  class="act-btn icon-only"
                  onclick={() => onUploadToFolder(fo.id)}
                  title="Upload file into {fo.name}"
                  aria-label="Upload into {fo.name}"
                >
                  ↑
                </button>
              </div>
            </div>

          {:else if row.file}
            {@const f = row.file}
            {@const driveLink = driveUrlForFile(f)}
            {@const inlineOk = canPreviewInline(f)}
            <div
              class="tree-row file-row"
              class:kbd-selected={isSearching && row.hitIndex === activeHitIdx}
              style="--depth: {row.depth};"
            >
              <a
                class="row-main file-main"
                href={inlineOk ? previewHrefForFile(f.id) : driveLink}
                target={inlineOk ? undefined : '_blank'}
                rel={inlineOk ? undefined : 'noopener noreferrer'}
                onclick={(e) => {
                  if (inlineOk && isPlainLeftClick(e)) {
                    e.preventDefault()
                    onSelectFile(f)
                  }
                }}
              >
                <span class="chevron-spacer"></span>
                <svg class="ico file-ico" viewBox="0 0 16 16" aria-hidden="true">
                  <path
                    fill="currentColor"
                    d="M3.5 1.5A1.5 1.5 0 0 0 2 3v10a1.5 1.5 0 0 0 1.5 1.5h9A1.5 1.5 0 0 0 14 13V5.62a1.5 1.5 0 0 0-.44-1.06L10.44 1.44A1.5 1.5 0 0 0 9.38 1H3.5Zm5.5 1.25V5.5h2.75L9 2.75Z"
                  />
                </svg>
                <div class="text-stack">
                  <div class="primary-line">
                    {#if isSearching && row.folderPath}
                      <span class="path-prefix">
                        {#each splitHighlighted(row.folderPath, row.pathPositions) as seg}
                          {#if seg.hit}<mark class="fzf-hl">{seg.text}</mark>{:else}{seg.text}{/if}
                        {/each}/
                      </span>
                    {/if}
                    <span class="file-name">
                      {#each splitHighlighted(f.name, row.namePositions) as seg}
                        {#if seg.hit}<mark class="fzf-hl">{seg.text}</mark>{:else}{seg.text}{/if}
                      {/each}
                    </span>
                  </div>
                  <!-- Mobile subtitle: Account + Size -->
                  <div class="mobile-sub">
                    <span class="sub-acc">
                      <i class="acc-dot" style="background: {f.accountColor};"></i>
                      <span class="sub-acc-email">{f.accountEmail}</span>
                    </span>
                    <span class="sub-size">· {formatBytes(f.sizeBytes)}</span>
                  </div>
                </div>
              </a>

              <!-- Desktop Columns -->
              <div class="col-acc desktop-only" title="{f.accountAlias} ({f.accountEmail})">
                <i class="acc-dot" style="background: {f.accountColor};"></i>
                <span class="acc-text">{f.accountEmail}</span>
              </div>

              <div class="col-size mono right desktop-only">{formatBytes(f.sizeBytes)}</div>
              <div class="col-date right muted desktop-only">{friendlyDate(f.createdAt)}</div>

              <div class="col-act">
                {#if !f.trashed}
                  {#if driveLink}
                    <button
                      class="act-btn"
                      class:copied={copiedKey === `file:${f.id}`}
                      onclick={(e) => copyLink(e, `file:${f.id}`, driveLink)}
                      title="Copy Google Drive link"
                      aria-label="Copy link for {f.name}"
                    >
                      {copiedKey === `file:${f.id}` ? '✓' : 'Copy'}
                    </button>
                    <a
                      class="act-btn icon-only"
                      href={driveLink}
                      target="_blank"
                      rel="noopener noreferrer"
                      title="Open in Google Drive"
                      aria-label="Open {f.name} in Google Drive"
                    >
                      ↗
                    </a>
                  {/if}
                  {#if f.origin !== 'existing'}
                    <a
                      class="act-btn icon-only desktop-only-inline"
                      href="/api/files/{f.id}/download"
                      download={f.name}
                      title="Download file"
                      aria-label="Download {f.name}"
                    >
                      ↓
                    </a>
                    <button
                      class="act-btn icon-only danger desktop-only-inline"
                      onclick={(e) => trashFile(e, f)}
                      title="Move to Trash"
                      aria-label="Move {f.name} to Trash"
                    >
                      ✕
                    </button>
                  {/if}
                {:else}
                  <button class="act-btn" onclick={(e) => restoreFile(e, f)}>Restore</button>
                  <button class="act-btn danger" onclick={(e) => purgeFile(e, f)}>Delete</button>
                {/if}
              </div>
            </div>
          {/if}
        {/each}
      </div>
    {/if}
  </div>
</div>

<style>
  .tree-container {
    flex: 1;
    display: flex;
    flex-direction: column;
    min-height: 0;
    background: var(--bg-canvas);
  }

  .inline-err {
    padding: 8px 16px;
    background: rgba(226, 85, 85, 0.16);
    border-bottom: 1px solid rgba(226, 85, 85, 0.35);
    color: #ffbaba;
    font-size: 13.5px;
    display: flex;
    justify-content: space-between;
    align-items: center;
  }
  .inline-err button {
    background: none;
    border: 0;
    padding: 4px 8px;
    cursor: pointer;
  }

  .scope-bar {
    min-height: 36px;
    padding: 4px 16px;
    background: #141816;
    border-bottom: 1px solid var(--border-subtle);
    display: flex;
    align-items: center;
    gap: 6px;
    font-size: 13px;
    flex-wrap: wrap;
  }

  .path-link {
    background: none;
    border: 0;
    padding: 3px 6px;
    color: var(--ink-secondary);
    cursor: pointer;
    border-radius: 4px;
    font-weight: 500;
  }
  .path-link:hover,
  .path-link.active {
    color: var(--ink-primary);
    background: rgba(255, 255, 255, 0.06);
  }
  .sep {
    color: var(--ink-muted);
  }
  .unscope-btn {
    margin-left: auto;
    background: none;
    border: 0;
    color: var(--accent-terra);
    font-weight: 600;
    cursor: pointer;
    font-size: 13px;
  }

  .inline-folder-form {
    padding: 8px 16px;
    background: #161b18;
    border-bottom: 1px solid var(--border-subtle);
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
    font-size: 13.5px;
  }
  .compact-in {
    max-width: 240px;
    min-height: 36px;
  }

  /* Desktop Grid */
  .tree-head,
  .tree-row {
    display: grid;
    grid-template-columns: minmax(220px, 1fr) 235px 88px 108px 152px;
    align-items: center;
    column-gap: 12px;
    padding: 0 16px;
  }

  .mobile-tree-bar {
    display: none;
  }

  .sr-only {
    position: absolute;
    width: 1px;
    height: 1px;
    padding: 0;
    margin: -1px;
    overflow: hidden;
    clip: rect(0, 0, 0, 0);
    white-space: nowrap;
    border: 0;
  }

  .tree-head {
    height: 34px;
    background: #151816;
    border-bottom: 1px solid var(--border-subtle);
    font-size: 12px;
    font-weight: 600;
    color: var(--ink-muted);
    position: sticky;
    top: 0;
    z-index: 10;
    user-select: none;
    flex-shrink: 0;
  }

  .tree-head .col-name {
    display: flex;
    align-items: center;
    gap: 12px;
  }

  .fzf-col-label {
    color: var(--accent-terra);
  }

  .fzf-meta-strip {
    min-height: 30px;
    padding: 4px 16px;
    background: #121614;
    border-bottom: 1px solid var(--border-subtle);
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    font-size: 12px;
    color: var(--ink-secondary);
    flex-shrink: 0;
  }

  .fzf-counts {
    display: flex;
    align-items: center;
    gap: 5px;
  }
  .fzf-counts strong {
    color: var(--ink-primary);
  }
  .fzf-ms {
    color: var(--ink-muted);
  }
  .fzf-updating {
    margin-left: 6px;
    color: #9be8e0;
  }
  .fzf-syntax-hint {
    font-size: 11px;
    color: var(--ink-muted);
  }

  .sort-btn {
    background: none;
    border: 0;
    padding: 0;
    color: inherit;
    font: inherit;
    cursor: pointer;
    text-align: left;
  }
  .sort-btn:not(:disabled):hover {
    color: var(--ink-primary);
  }
  .sort-btn:disabled {
    cursor: default;
  }
  .right {
    text-align: right;
  }

  .new-folder-pill {
    background: rgba(242, 237, 226, 0.06);
    border: 1px solid var(--border-subtle);
    border-radius: 6px;
    padding: 2px 9px;
    font-size: 11.5px;
    color: var(--ink-secondary);
    cursor: pointer;
  }
  .new-folder-pill:hover {
    color: var(--ink-primary);
    border-color: var(--border-strong);
  }

  .tree-body {
    flex: 1;
    overflow-y: auto;
    -webkit-overflow-scrolling: touch;
  }

  .virtual-spacer {
    box-sizing: border-box;
  }

  /* Strict row height enables jitter-free O(1) virtual scrolling across 1M+ rows */
  .tree-row {
    height: 40px;
    border-bottom: 1px solid rgba(242, 237, 226, 0.05);
    font-size: 14px;
    box-sizing: border-box;
  }

  .tree-row:hover {
    background: rgba(242, 237, 226, 0.045);
  }

  .tree-row.kbd-selected {
    background: rgba(224, 109, 83, 0.13);
    box-shadow: inset 3px 0 0 var(--accent-terra);
  }

  .aux-row {
    grid-template-columns: 1fr;
  }

  .load-more-btn {
    height: 30px;
    padding: 0 12px;
    border-radius: 6px;
    border: 1px solid var(--border-subtle);
    background: rgba(242, 237, 226, 0.05);
    color: var(--accent-terra);
    font-size: 12.5px;
    font-weight: 600;
    cursor: pointer;
    justify-self: start;
  }
  .load-more-btn:hover {
    background: rgba(242, 237, 226, 0.1);
    border-color: var(--border-strong);
  }

  .row-main {
    width: 100%;
    height: 39px;
    background: none;
    border: 0;
    padding: 0;
    padding-left: calc(var(--depth, 0) * 18px);
    display: flex;
    align-items: center;
    gap: 8px;
    text-align: left;
    cursor: pointer;
    min-width: 0;
    text-decoration: none;
    color: inherit;
    background-image: repeating-linear-gradient(
      to right,
      transparent 0,
      transparent 7px,
      rgba(242, 237, 226, 0.07) 7px,
      rgba(242, 237, 226, 0.07) 8px,
      transparent 8px,
      transparent 18px
    );
    background-size: calc(var(--depth, 0) * 18px) 100%;
    background-repeat: no-repeat;
  }

  .chevron {
    width: 14px;
    font-size: 12px;
    color: var(--ink-secondary);
    flex-shrink: 0;
    text-align: center;
  }

  .chevron-spacer {
    width: 14px;
    flex-shrink: 0;
  }

  .ico {
    width: 16px;
    height: 16px;
    flex-shrink: 0;
  }

  .folder-ico {
    color: #e2b354;
  }

  .file-ico {
    color: #8f968e;
  }

  .text-stack {
    min-width: 0;
    flex: 1;
    display: flex;
    flex-direction: column;
  }

  .primary-line {
    display: flex;
    align-items: center;
    gap: 5px;
    min-width: 0;
  }

  .path-prefix {
    color: var(--ink-muted);
    font-size: 12.5px;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    max-width: 42%;
    flex-shrink: 1;
  }

  .folder-name {
    font-weight: 600;
    color: #f4f0e6;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .folder-count {
    font-size: 11.5px;
    color: var(--ink-muted);
    background: rgba(242, 237, 226, 0.06);
    padding: 0 6px;
    border-radius: 999px;
    flex-shrink: 0;
  }

  .file-name {
    font-weight: 500;
    color: #e6e2d8;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .file-main:hover .file-name {
    color: #ffffff;
    text-decoration: underline;
    text-underline-offset: 2px;
  }

  .fzf-hl {
    background: rgba(224, 109, 83, 0.24);
    color: #ffb899;
    font-weight: 700;
    border-radius: 2px;
    padding: 0;
  }

  .mobile-sub {
    display: none;
  }

  .col-acc {
    min-width: 0;
    display: flex;
    align-items: center;
    gap: 7px;
    font-size: 12.5px;
    color: var(--ink-secondary);
  }

  .acc-dot {
    width: 8px;
    height: 8px;
    border-radius: 2.5px;
    flex-shrink: 0;
    display: inline-block;
  }

  .multi-acc-dots {
    display: inline-flex;
    align-items: center;
    gap: 3px;
    flex-shrink: 0;
  }

  .acc-more-badge {
    font-size: 11px;
    font-weight: 600;
    color: var(--ink-muted);
    background: rgba(242, 237, 226, 0.07);
    padding: 0 5px;
    border-radius: 999px;
    flex-shrink: 0;
  }

  .acc-text {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .col-size,
  .col-date {
    font-size: 12.5px;
    white-space: nowrap;
  }

  .col-act {
    display: flex;
    justify-content: flex-end;
    align-items: center;
    gap: 5px;
  }

  .act-btn {
    height: 28px;
    padding: 0 9px;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    border-radius: 6px;
    border: 1px solid var(--border-subtle);
    background: rgba(242, 237, 226, 0.045);
    color: var(--ink-secondary);
    font-size: 12px;
    font-weight: 600;
    cursor: pointer;
    text-decoration: none;
    white-space: nowrap;
  }
  .act-btn.icon-only {
    width: 28px;
    padding: 0;
    font-size: 13px;
  }
  .act-btn:hover {
    background: rgba(242, 237, 226, 0.12);
    border-color: var(--border-strong);
    color: var(--ink-primary);
  }
  .act-btn.danger:hover {
    color: #ff9c9c;
    border-color: rgba(226, 85, 85, 0.45);
    background: rgba(226, 85, 85, 0.14);
  }
  .act-btn.copied {
    color: #a6eab4;
    border-color: rgba(132, 169, 140, 0.5);
    background: rgba(132, 169, 140, 0.2);
  }

  .tree-empty {
    padding: 44px 18px;
    text-align: center;
    color: var(--ink-secondary);
    font-size: 14.5px;
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    min-height: 240px;
  }
  .tree-empty p {
    margin: 0;
    max-width: 390px;
    line-height: 1.5;
  }
  .empty-card {
    width: 100%;
    max-width: 410px;
    padding: 24px 20px;
    border-radius: var(--radius-md);
    background: rgba(23, 26, 24, 0.72);
    border: 1px solid var(--border-subtle);
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 10px;
  }
  .empty-card h3 {
    font-size: 17px;
    color: var(--ink-primary);
  }
  .empty-card p strong {
    color: var(--ink-primary);
  }
  .empty-actions {
    margin-top: 6px;
    display: flex;
    align-items: center;
    justify-content: center;
    gap: 8px;
    flex-wrap: wrap;
  }

  .muted {
    color: var(--ink-muted);
  }

  /* Tablet & Phone Responsive Layout */
  @media (max-width: 960px) {
    .tree-head,
    .tree-row {
      grid-template-columns: minmax(175px, 1fr) 185px 80px 148px;
    }
    .col-date {
      display: none;
    }
  }

  @media (max-width: 720px) {
    .tree-head,
    .desktop-only,
    .desktop-only-inline {
      display: none !important;
    }

    .mobile-tree-bar {
      min-height: 36px;
      padding: 4px 12px;
      background: #141816;
      border-bottom: 1px solid var(--border-subtle);
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 8px;
      flex-shrink: 0;
    }

    .mobile-sort-group {
      display: flex;
      align-items: center;
      gap: 6px;
      min-width: 0;
    }

    .mobile-sort-select {
      height: 28px;
      padding: 0 8px;
      border-radius: 6px;
      border: 1px solid var(--border-subtle);
      background: #101311;
      color: var(--ink-secondary);
      font-size: 12px;
      font-weight: 600;
    }

    .mobile-sort-dir {
      height: 28px;
      padding: 0 8px;
      border-radius: 6px;
      border: 1px solid var(--border-subtle);
      background: rgba(242, 237, 226, 0.04);
      color: var(--ink-secondary);
      font-size: 12px;
      font-weight: 600;
      cursor: pointer;
      white-space: nowrap;
    }

    .mobile-folder-pill {
      height: 28px;
      padding: 0 10px;
      font-size: 12px;
      font-weight: 600;
      display: inline-flex;
      align-items: center;
      white-space: nowrap;
    }

    .scope-bar,
    .inline-folder-form,
    .fzf-meta-strip {
      padding-left: 12px;
      padding-right: 12px;
    }

    .tree-row {
      grid-template-columns: minmax(0, 1fr) auto;
      height: 60px;
      padding: 0 12px;
      column-gap: 8px;
    }

    .aux-row {
      grid-template-columns: 1fr;
    }

    .row-main {
      height: 59px;
      padding-left: calc(min(var(--depth, 0), 5) * 13px);
      background-image: repeating-linear-gradient(
        to right,
        transparent 0,
        transparent 5px,
        rgba(242, 237, 226, 0.08) 5px,
        rgba(242, 237, 226, 0.08) 6px,
        transparent 6px,
        transparent 13px
      );
      background-size: calc(min(var(--depth, 0), 5) * 13px) 100%;
    }

    .folder-name,
    .file-name {
      font-size: 14.5px;
    }

    .mobile-sub {
      display: flex;
      align-items: center;
      gap: 5px;
      margin-top: 2px;
      font-size: 12px;
      color: var(--ink-muted);
      min-width: 0;
      overflow: hidden;
      white-space: nowrap;
    }

    .sub-acc {
      display: inline-flex;
      align-items: center;
      gap: 5px;
      min-width: 0;
      overflow: hidden;
    }

    .sub-acc-email {
      min-width: 0;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .sub-size {
      flex-shrink: 0;
      white-space: nowrap;
    }

    .act-btn {
      height: 34px;
      padding: 0 10px;
      font-size: 12px;
    }
    .act-btn.icon-only {
      width: 34px;
      font-size: 14px;
    }
  }
</style>
