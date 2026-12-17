<script lang="ts">
  import { driveUrlForFile, formatBytes, formatShortDate } from '../api'
  import type { FileItem } from '../types'

  let {
    file,
    onClose,
    onNotifyCopied,
  }: {
    file: FileItem
    onClose: () => void
    onNotifyCopied?: () => void
  } = $props()

  let textContent = $state('')
  let textLoading = $state(false)
  let copied = $state(false)

  const previewUrl = $derived(`/api/files/${file.id}/preview`)
  const downloadUrl = $derived(`/api/files/${file.id}/download`)
  const driveLink = $derived(driveUrlForFile(file))

  async function copyDriveLink() {
    if (!driveLink) return
    await navigator.clipboard.writeText(driveLink)
    copied = true
    onNotifyCopied?.()
    setTimeout(() => {
      copied = false
    }, 1800)
  }

  const previewKind = $derived.by(() => {
    if (file.origin === 'existing') return 'external'
    const m = file.mimeType.toLowerCase()
    if (
      ['image/jpeg', 'image/png', 'image/gif', 'image/webp', 'image/avif', 'image/bmp'].includes(m) ||
      m === 'application/vnd.google-apps.drawing'
    ) {
      return 'image'
    }
    if (m.startsWith('video/')) return 'video'
    if (m.startsWith('audio/')) return 'audio'
    if (
      m === 'application/pdf' ||
      m === 'application/vnd.google-apps.document' ||
      m === 'application/vnd.google-apps.spreadsheet' ||
      m === 'application/vnd.google-apps.presentation'
    ) {
      return 'pdf'
    }
    if (m === 'text/plain') return 'text'
    return 'external'
  })

  $effect(() => {
    const kind = previewKind
    const url = previewUrl
    const size = file.sizeBytes

    if (kind !== 'text') {
      textContent = ''
      textLoading = false
      return
    }
    if (size > 512 * 1024) {
      textContent = 'Text file exceeds 512 KB inline preview limit — use Download or Open in Drive.'
      textLoading = false
      return
    }

    const ctrl = new AbortController()
    textContent = ''
    textLoading = true

    fetch(url, { credentials: 'same-origin', signal: ctrl.signal })
      .then((r) => {
        if (!r.ok) throw new Error(`HTTP ${r.status}`)
        return r.text()
      })
      .then((txt) => {
        if (!ctrl.signal.aborted) {
          textContent = txt
        }
      })
      .catch((err: any) => {
        if (err?.name === 'AbortError' || ctrl.signal.aborted) return
        textContent = 'Could not load preview.'
      })
      .finally(() => {
        if (!ctrl.signal.aborted) {
          textLoading = false
        }
      })

    return () => ctrl.abort()
  })
</script>

<!-- svelte-ignore a11y_click_events_have_key_events -->
<!-- svelte-ignore a11y_no_static_element_interactions -->
<div class="modal-backdrop" onclick={onClose}>
  <div
    class="preview-dialog"
    class:compact={previewKind === 'audio' || previewKind === 'external'}
    onclick={(e) => e.stopPropagation()}
  >
    <header class="preview-header">
      <div class="header-top-line">
        <div class="title-wrap">
          <h3>{file.name}</h3>
          <div class="provenance-row">
            <span class="account-pill">
              <span class="tile-swatch" style="background: {file.accountColor};"></span>
              <strong>{file.accountEmail}</strong>
            </span>
            <span class="meta-chip">{formatBytes(file.sizeBytes)}</span>
            <span class="meta-chip">{formatShortDate(file.createdAt)}</span>
          </div>
        </div>

        <button class="btn btn-sm btn-ghost btn-icon close-top-btn" onclick={onClose} aria-label="Close">✕</button>
      </div>

      <div class="header-actions">
        {#if driveLink}
          <button class="btn btn-sm" onclick={copyDriveLink}>
            {copied ? '✓ Copied' : 'Copy Link'}
          </button>
          <a class="btn btn-sm" href={driveLink} target="_blank" rel="noopener noreferrer">
            Open in Drive ↗
          </a>
        {/if}
        {#if file.origin !== 'existing'}
          <a class="btn btn-sm btn-primary" href={downloadUrl} download={file.name}>
            Download
          </a>
        {/if}
      </div>
    </header>

    <div class="preview-stage">
      {#if previewKind === 'image'}
        <img src={previewUrl} alt={file.name} class="preview-img" />
      {:else if previewKind === 'video'}
        <!-- svelte-ignore a11y_media_has_caption -->
        <video controls autoplay playsinline class="preview-video" src={previewUrl}></video>
      {:else if previewKind === 'audio'}
        <div class="simple-box">
          <audio controls autoplay src={previewUrl}></audio>
        </div>
      {:else if previewKind === 'pdf'}
        <iframe src={previewUrl} title={file.name} class="preview-frame"></iframe>
      {:else if previewKind === 'text'}
        <pre class="preview-text mono">{textLoading ? 'Loading…' : textContent}</pre>
      {:else}
        <div class="simple-box">
          <p>Open this file directly in Google Drive to view or download it.</p>
          {#if driveLink}
            <a class="btn btn-primary" href={driveLink} target="_blank" rel="noopener noreferrer">
              Open in Google Drive ↗
            </a>
          {/if}
        </div>
      {/if}
    </div>
  </div>
</div>

<style>
  .preview-dialog {
    width: 100%;
    max-width: 1040px;
    height: min(88dvh, 840px);
    background: var(--bg-surface);
    border: 1px solid var(--border-strong);
    border-radius: var(--radius-lg);
    box-shadow: var(--shadow-panel);
    display: flex;
    flex-direction: column;
    overflow: hidden;
  }

  .preview-dialog.compact {
    max-width: 480px;
    height: auto;
  }

  @media (max-width: 640px) {
    .preview-dialog {
      height: 92dvh;
      border-radius: 18px 18px 0 0;
      padding-bottom: env(safe-area-inset-bottom, 10px);
    }
    .preview-dialog.compact {
      height: auto;
    }
  }

  .preview-header {
    padding: 13px 16px;
    border-bottom: 1px solid var(--border-subtle);
    display: flex;
    flex-direction: column;
    gap: 10px;
  }

  .header-top-line {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 10px;
    min-width: 0;
  }

  .title-wrap {
    min-width: 0;
    flex: 1;
  }

  .title-wrap h3 {
    font-size: 16.5px;
    margin-bottom: 6px;
    overflow-wrap: anywhere;
  }

  .provenance-row {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
    min-width: 0;
  }

  .meta-chip {
    font-size: 12.5px;
    color: var(--ink-secondary);
    white-space: nowrap;
  }

  .header-actions {
    display: flex;
    align-items: center;
    gap: 6px;
    flex-wrap: wrap;
  }

  .close-top-btn {
    flex-shrink: 0;
  }

  .preview-stage {
    flex: 1;
    background: #0b0d0c;
    display: flex;
    align-items: center;
    justify-content: center;
    overflow: auto;
    padding: 12px;
  }

  .preview-img {
    max-width: 100%;
    max-height: 100%;
    object-fit: contain;
    border-radius: 6px;
  }

  .preview-video {
    max-width: 100%;
    max-height: 100%;
    border-radius: 6px;
    background: #000;
  }

  .preview-frame {
    width: 100%;
    height: 100%;
    border: 0;
    border-radius: 6px;
    background: #fff;
  }

  .preview-text {
    width: 100%;
    height: 100%;
    margin: 0;
    padding: 14px;
    overflow: auto;
    background: #111412;
    border: 1px solid var(--border-subtle);
    border-radius: 6px;
    font-size: 13.5px;
    white-space: pre-wrap;
  }

  .simple-box {
    text-align: center;
    padding: 24px 18px;
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 14px;
  }
  .simple-box p {
    margin: 0;
    color: var(--ink-secondary);
    font-size: 14px;
  }
</style>
