<script lang="ts">
  import { apiRequest, canPreviewInline, driveUrlForFile, driveUrlForFolder, formatBytes } from '../api'
  import { isPlainLeftClick } from '../router'
  import type { DriveAccount, FileItem, FolderItem } from '../types'

  let {
    files,
    folders,
    accounts,
    selectedAccountId,
    rootFolderId,
    viewSection,
    searchQuery,
    expandedIds,
    loading,
    onToggleFolder,
    onFocusFolder,
    onSelectFile,
    onUploadToFolder,
    onRefresh,
    onOpenConnectDrive,
    onNotifyCopied,
  }: {
    files: FileItem[]
    folders: FolderItem[]
    accounts: DriveAccount[]
    selectedAccountId: string
    rootFolderId: string
    viewSection: 'files' | 'trash'
    searchQuery: string
    expandedIds: Set<string>
    loading: boolean
    onToggleFolder: (id: string) => void
    onFocusFolder: (id: string) => void
    onSelectFile: (file: FileItem) => void
    onUploadToFolder: (folderId: string | null) => void
    onRefresh: () => Promise<void>
    onOpenConnectDrive: () => void
    onNotifyCopied?: () => void
  } = $props()

  type SortField = 'name' | 'account' | 'size' | 'date'
  let sortBy = $state<SortField>('name')
  let sortAsc = $state(true)

  let creatingUnderParent = $state<string | null | undefined>(undefined)
  let newFolderName = $state('')
  let actionErr = $state('')
  let copiedKey = $state('')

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

  interface FolderStats {
    totalFiles: number
    totalBytes: number
    folderAccounts: DriveAccount[]
    fullPath: string
    matchesSearch: boolean
  }

  interface TreeRow {
    key: string
    kind: 'folder' | 'file'
    depth: number
    folder?: FolderItem
    stats?: FolderStats
    expanded?: boolean
    file?: FileItem
  }

  let searchTokens = $derived(
    searchQuery
      .trim()
      .toLowerCase()
      .split(/\s+/)
      .filter(Boolean)
  )

  let isSearching = $derived(searchTokens.length > 0)

  function matchesAllTokens(haystack: string, tokens: string[]): boolean {
    const lower = haystack.toLowerCase()
    for (const t of tokens) {
      if (!lower.includes(t)) return false
    }
    return true
  }

  function compareFiles(a: FileItem, b: FileItem): number {
    let cmp = 0
    if (sortBy === 'name') {
      cmp = a.name.localeCompare(b.name, undefined, { sensitivity: 'base', numeric: true })
    } else if (sortBy === 'account') {
      cmp = a.accountEmail.localeCompare(b.accountEmail) || a.name.localeCompare(b.name)
    } else if (sortBy === 'size') {
      cmp = a.sizeBytes - b.sizeBytes
    } else {
      cmp = a.createdAt.localeCompare(b.createdAt)
    }
    return sortAsc ? cmp : -cmp
  }

  let treeData = $derived.by(() => {
    const accountFilteredFiles = selectedAccountId
      ? files.filter((f) => f.accountId === selectedAccountId)
      : files

    if (viewSection === 'trash') {
      const matchedTrash = isSearching
        ? accountFilteredFiles.filter((f) =>
            matchesAllTokens(`${f.name} ${f.accountEmail} ${f.accountAlias}`, searchTokens)
          )
        : [...accountFilteredFiles]
      matchedTrash.sort(compareFiles)
      const rows: TreeRow[] = matchedTrash.map((f) => ({
        key: `file:${f.id}`,
        kind: 'file',
        depth: 0,
        file: f,
      }))
      return { rows, breadcrumbs: [] as FolderItem[] }
    }

    const folderById = new Map<string, FolderItem>()
    const childFolders = new Map<string, FolderItem[]>()
    for (const fo of folders) {
      folderById.set(fo.id, fo)
      const pid = fo.parentId || ''
      const arr = childFolders.get(pid)
      if (arr) arr.push(fo)
      else childFolders.set(pid, [fo])
    }

    const pathCache = new Map<string, string>()
    function getFullPath(fid: string): string {
      if (!fid) return ''
      if (pathCache.has(fid)) return pathCache.get(fid)!
      const seen = new Set<string>()
      const parts: string[] = []
      let curr: string | null = fid
      while (curr && !seen.has(curr)) {
        seen.add(curr)
        const fo = folderById.get(curr)
        if (!fo) break
        parts.unshift(fo.name)
        curr = fo.parentId
      }
      const res = parts.join('/')
      pathCache.set(fid, res)
      return res
    }

    const breadcrumbs: FolderItem[] = []
    if (rootFolderId && folderById.has(rootFolderId)) {
      let curr: string | null = rootFolderId
      const seen = new Set<string>()
      while (curr && !seen.has(curr)) {
        seen.add(curr)
        const fo = folderById.get(curr)
        if (!fo) break
        breadcrumbs.unshift(fo)
        curr = fo.parentId
      }
    }

    const filesByFolder = new Map<string, FileItem[]>()
    for (const f of accountFilteredFiles) {
      const fid = f.folderId && folderById.has(f.folderId) ? f.folderId : ''
      const fPath = getFullPath(fid)
      if (
        isSearching &&
        !matchesAllTokens(`${fPath}/${f.name} ${f.accountEmail} ${f.accountAlias}`, searchTokens)
      ) {
        continue
      }
      const arr = filesByFolder.get(fid)
      if (arr) arr.push(f)
      else filesByFolder.set(fid, [f])
    }
    for (const arr of filesByFolder.values()) {
      arr.sort(compareFiles)
    }

    const accountById = new Map<string, DriveAccount>()
    for (const acc of accounts) accountById.set(acc.id, acc)

    const statsByFolder = new Map<string, FolderStats>()
    const visitedStats = new Set<string>()

    function computeStats(fid: string): FolderStats {
      if (statsByFolder.has(fid)) return statsByFolder.get(fid)!
      if (visitedStats.has(fid)) {
        return { totalFiles: 0, totalBytes: 0, folderAccounts: [], fullPath: '', matchesSearch: false }
      }
      visitedStats.add(fid)

      const fo = folderById.get(fid)
      const fullPath = getFullPath(fid)
      const directFiles = filesByFolder.get(fid) || []
      let totalFiles = directFiles.length
      let totalBytes = 0
      const accIdSet = new Set<string>()

      for (const f of directFiles) {
        totalBytes += f.sizeBytes
        accIdSet.add(f.accountId)
      }
      if (fo?.accountIds) {
        for (const aid of fo.accountIds) {
          if (!selectedAccountId || aid === selectedAccountId) {
            accIdSet.add(aid)
          }
        }
      }

      let childMatched = false
      for (const sub of childFolders.get(fid) || []) {
        const subStats = computeStats(sub.id)
        totalFiles += subStats.totalFiles
        totalBytes += subStats.totalBytes
        for (const a of subStats.folderAccounts) accIdSet.add(a.id)
        if (subStats.matchesSearch) childMatched = true
      }

      const folderAccounts = accounts.filter((a) => accIdSet.has(a.id))
      for (const aid of accIdSet) {
        if (!folderAccounts.some((a) => a.id === aid) && accountById.has(aid)) {
          folderAccounts.push(accountById.get(aid)!)
        }
      }

      const accSearchText = folderAccounts.map((a) => `${a.email} ${a.alias}`).join(' ')
      const selfNameMatched = isSearching && matchesAllTokens(`${fullPath} ${accSearchText}`, searchTokens)
      const hasRelevantContent = isSearching
        ? totalFiles > 0 || selfNameMatched || childMatched
        : selectedAccountId
          ? totalFiles > 0 || accIdSet.has(selectedAccountId)
          : true

      const st: FolderStats = {
        totalFiles,
        totalBytes,
        folderAccounts,
        fullPath,
        matchesSearch: hasRelevantContent,
      }
      statsByFolder.set(fid, st)
      return st
    }

    for (const fo of folders) computeStats(fo.id)

    const rows: TreeRow[] = []
    const walkGuard = new Set<string>()

    function emitLevel(parentId: string, depth: number) {
      const subFolders = [...(childFolders.get(parentId) || [])]
      subFolders.sort((a, b) => {
        const sa = statsByFolder.get(a.id)
        const sb = statsByFolder.get(b.id)
        let cmp = 0
        if (sortBy === 'account') {
          const ea = sa?.folderAccounts[0]?.email || ''
          const eb = sb?.folderAccounts[0]?.email || ''
          cmp = ea.localeCompare(eb) || a.name.localeCompare(b.name, undefined, { sensitivity: 'base', numeric: true })
        } else if (sortBy === 'size') {
          cmp = (sa?.totalBytes || 0) - (sb?.totalBytes || 0)
        } else if (sortBy === 'date') {
          cmp = a.updatedAt.localeCompare(b.updatedAt)
        } else {
          cmp = a.name.localeCompare(b.name, undefined, { sensitivity: 'base', numeric: true })
        }
        return sortAsc ? cmp : -cmp
      })

      for (const fo of subFolders) {
        if (walkGuard.has(fo.id)) continue
        walkGuard.add(fo.id)
        const st = statsByFolder.get(fo.id)!
        if (!st.matchesSearch) continue

        const isOpen = isSearching || expandedIds.has(fo.id)
        rows.push({
          key: `folder:${fo.id}`,
          kind: 'folder',
          depth,
          folder: fo,
          stats: st,
          expanded: isOpen,
        })
        if (isOpen) {
          emitLevel(fo.id, depth + 1)
        }
      }

      const levelFiles = filesByFolder.get(parentId) || []
      for (const f of levelFiles) {
        rows.push({
          key: `file:${f.id}`,
          kind: 'file',
          depth,
          file: f,
        })
      }
    }

    const startRoot = rootFolderId && folderById.has(rootFolderId) ? rootFolderId : ''
    emitLevel(startRoot, 0)

    return { rows, breadcrumbs }
  })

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

  {#if rootFolderId && treeData.breadcrumbs.length > 0 && viewSection === 'files'}
    <div class="scope-bar">
      <button class="path-link" onclick={() => onFocusFolder('')}>All Files</button>
      {#each treeData.breadcrumbs as bc (bc.id)}
        <span class="sep">/</span>
        <button class="path-link" class:active={bc.id === rootFolderId} onclick={() => onFocusFolder(bc.id)}>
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

  <!-- Desktop Column Header (hidden on small phone screens where 2-line cards show) -->
  <div class="tree-head">
    <div class="col-name">
      <button class="sort-btn" onclick={() => toggleSort('name')}>
        Name {sortBy === 'name' ? (sortAsc ? '↑' : '↓') : ''}
      </button>
      {#if viewSection === 'files'}
        <button
          class="new-folder-pill"
          onclick={() => (creatingUnderParent = rootFolderId || null)}
        >
          + New Folder
        </button>
      {/if}
    </div>
    <button class="col-acc sort-btn" onclick={() => toggleSort('account')}>
      Google Account {sortBy === 'account' ? (sortAsc ? '↑' : '↓') : ''}
    </button>
    <button class="col-size sort-btn right" onclick={() => toggleSort('size')}>
      Size {sortBy === 'size' ? (sortAsc ? '↑' : '↓') : ''}
    </button>
    <button class="col-date sort-btn right" onclick={() => toggleSort('date')}>
      Date {sortBy === 'date' ? (sortAsc ? '↑' : '↓') : ''}
    </button>
    <div class="col-act right">Links</div>
  </div>

  <!-- Tree Body -->
  <div class="tree-body">
    {#if loading && files.length === 0 && folders.length === 0}
      <div class="tree-empty">Loading your files…</div>
    {:else if accounts.length === 0}
      <div class="tree-empty">
        <h3>No Google accounts connected yet</h3>
        <p>Connect your Google Drive accounts to see all your files and folders in one place.</p>
        <button class="btn btn-primary" onclick={onOpenConnectDrive}>+ Add Google Account</button>
      </div>
    {:else if treeData.rows.length === 0}
      <div class="tree-empty">
        {#if isSearching}
          No files or folders found for "{searchQuery}".
        {:else if viewSection === 'trash'}
          Trash is empty.
        {:else}
          No files found yet. Tap <strong>Refresh</strong> to load files from Google Drive, or <strong>Upload</strong> to add a file.
        {/if}
      </div>
    {:else}
      {#each treeData.rows as row (row.key)}
        {#if row.kind === 'folder' && row.folder && row.stats}
          {@const fo = row.folder}
          {@const st = row.stats}
          {@const folderLink = driveUrlForFolder(fo)}
          <div class="tree-row folder-row" style="--depth: {row.depth};">
            <button
              class="row-main"
              onclick={() => onToggleFolder(fo.id)}
              aria-expanded={row.expanded}
            >
              <span class="chevron">{row.expanded ? '▾' : '▸'}</span>
              <svg class="ico folder-ico" viewBox="0 0 16 16" aria-hidden="true">
                <path
                  fill="currentColor"
                  d="M1.75 2.5A1.25 1.25 0 0 0 .5 3.75v8.5c0 .69.56 1.25 1.25 1.25h12.5c.69 0 1.25-.56 1.25-1.25v-7c0-.69-.56-1.25-1.25-1.25H7.62L6.15 2.78A.75.75 0 0 0 5.6 2.5H1.75Z"
                />
              </svg>
              <div class="text-stack">
                <div class="primary-line">
                  <span class="folder-name">{fo.name}</span>
                  <span class="folder-count">{st.totalFiles}</span>
                </div>
                <!-- Mobile subtitle: Account + Size -->
                <div class="mobile-sub">
                  {#if st.folderAccounts.length > 0}
                    <span class="sub-acc">
                      <i class="acc-dot" style="background: {st.folderAccounts[0].color};"></i>
                      <span>
                        {st.folderAccounts[0].email}{st.folderAccounts.length > 1 ? ` +${st.folderAccounts.length - 1}` : ''}
                      </span>
                    </span>
                  {/if}
                  {#if st.totalBytes > 0}
                    <span>· {formatBytes(st.totalBytes)}</span>
                  {/if}
                </div>
              </div>
            </button>

            <!-- Desktop Account Column -->
            <div
              class="col-acc desktop-only"
              title={st.folderAccounts.map((a) => `${a.alias} (${a.email})`).join(', ')}
            >
              {#if st.folderAccounts.length === 1}
                <i class="acc-dot" style="background: {st.folderAccounts[0].color};"></i>
                <span class="acc-text">{st.folderAccounts[0].email}</span>
              {:else if st.folderAccounts.length > 1}
                <span class="multi-acc">
                  {#each st.folderAccounts as acc, idx (acc.id)}
                    <span class="multi-acc-item">
                      <i class="acc-dot" style="background: {acc.color};"></i>
                      <span>{acc.email}{idx < st.folderAccounts.length - 1 ? ',' : ''}</span>
                    </span>
                  {/each}
                </span>
              {:else}
                <span class="muted">—</span>
              {/if}
            </div>

            <div class="col-size mono right muted desktop-only">
              {st.totalBytes > 0 ? formatBytes(st.totalBytes) : '—'}
            </div>
            <div class="col-date right muted desktop-only">{friendlyDate(fo.updatedAt)}</div>

            <!-- Always-visible touch-friendly actions -->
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
          <div class="tree-row file-row" style="--depth: {row.depth};">
            <a
              class="row-main file-main"
              href={inlineOk ? `?preview=${encodeURIComponent(f.id)}` : driveLink}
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
                  <span class="file-name">{f.name}</span>
                </div>
                <!-- Mobile subtitle: Account + Size -->
                <div class="mobile-sub">
                  <span class="sub-acc">
                    <i class="acc-dot" style="background: {f.accountColor};"></i>
                    <span>{f.accountEmail}</span>
                  </span>
                  <span>· {formatBytes(f.sizeBytes)}</span>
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

            <!-- Always-visible touch-friendly actions -->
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
  .path-link:hover, .path-link.active {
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
    grid-template-columns: minmax(220px, 1fr) 245px 90px 110px 128px;
    align-items: center;
    column-gap: 12px;
    padding: 0 16px;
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
  }

  .tree-head .col-name {
    display: flex;
    align-items: center;
    gap: 12px;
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
  .sort-btn:hover {
    color: var(--ink-primary);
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

  .tree-row {
    min-height: 38px;
    border-bottom: 1px solid rgba(242, 237, 226, 0.05);
    font-size: 14px;
  }

  .tree-row:hover {
    background: rgba(242, 237, 226, 0.045);
  }

  .row-main {
    width: 100%;
    min-height: 38px;
    background: none;
    border: 0;
    padding: 4px 0;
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
    gap: 7px;
    min-width: 0;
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

  .multi-acc {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    overflow: hidden;
    white-space: nowrap;
    min-width: 0;
  }

  .multi-acc-item {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    min-width: 0;
  }

  .acc-text {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .col-size,
  .col-date {
    font-size: 12.5px;
    white-space: nowrap;
  }

  /* Always visible action buttons (works on iPad, Android tablets, phones, and desktop) */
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
    padding: 56px 24px;
    text-align: center;
    color: var(--ink-secondary);
    font-size: 14.5px;
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 12px;
  }
  .tree-empty p {
    margin: 0;
    max-width: 360px;
  }

  .muted {
    color: var(--ink-muted);
  }

  /* Tablet & Phone Responsive Layout */
  @media (max-width: 960px) {
    .tree-head,
    .tree-row {
      grid-template-columns: minmax(180px, 1fr) 190px 82px 116px;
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

    .tree-row {
      grid-template-columns: minmax(0, 1fr) auto;
      min-height: 58px;
      padding: 4px 12px;
      column-gap: 8px;
    }

    .row-main {
      min-height: 50px;
      padding: 6px 0;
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
      font-size: 15px;
    }

    .mobile-sub {
      display: flex;
      align-items: center;
      gap: 6px;
      margin-top: 2px;
      font-size: 12px;
      color: var(--ink-muted);
      overflow: hidden;
      white-space: nowrap;
    }

    .sub-acc {
      display: inline-flex;
      align-items: center;
      gap: 5px;
      overflow: hidden;
      text-overflow: ellipsis;
    }

    .act-btn {
      height: 36px;
      padding: 0 11px;
      font-size: 12.5px;
    }
    .act-btn.icon-only {
      width: 36px;
      font-size: 15px;
    }
  }
</style>
