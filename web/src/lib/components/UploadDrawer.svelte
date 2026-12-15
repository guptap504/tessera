<script lang="ts">
  import { formatBytes } from '../api'
  import type { UploadJob } from '../types'

  let {
    jobs,
    collapsed,
    onToggleCollapse,
    onClearCompleted,
  }: {
    jobs: UploadJob[]
    collapsed: boolean
    onToggleCollapse: () => void
    onClearCompleted: () => void
  } = $props()

  let activeCount = $derived(jobs.filter((j) => j.status === 'uploading' || j.status === 'queued').length)
  let doneCount = $derived(jobs.filter((j) => j.status === 'done').length)
</script>

{#if jobs.length > 0}
  <aside class="upload-dock">
    <header class="dock-header">
      <button class="dock-toggle" onclick={onToggleCollapse}>
        <span class="status-led" class:busy={activeCount > 0}></span>
        <span>
          {#if activeCount > 0}
            Uploading {activeCount} {activeCount === 1 ? 'file' : 'files'}…
          {:else}
            {doneCount} of {jobs.length} uploaded
          {/if}
        </span>
      </button>
      <div class="dock-actions">
        {#if activeCount === 0}
          <button class="btn btn-sm btn-ghost" onclick={onClearCompleted}>Close</button>
        {/if}
        <button class="btn btn-sm btn-ghost" onclick={onToggleCollapse} aria-label="Toggle upload list">
          {collapsed ? '▲' : '▼'}
        </button>
      </div>
    </header>

    {#if !collapsed}
      <div class="dock-list">
        {#each jobs as job (job.id)}
          <div class="job-row">
            <div class="job-top">
              <span class="job-name" title={job.fileName}>{job.fileName}</span>
              <span class="job-size mono">{formatBytes(job.sizeBytes)}</span>
            </div>

            {#if job.status === 'uploading' || job.status === 'queued'}
              <div class="progress-bar">
                <div class="progress-fill" style="width: {job.progress}%;"></div>
              </div>
              <div class="job-meta">
                <span>{job.status === 'queued' ? 'Waiting…' : `${job.progress}%`}</span>
              </div>
            {:else if job.status === 'done'}
              <div class="job-routed">
                <span class="ok-tag">✓ Saved to</span>
                <span class="account-pill">
                  <span class="tile-swatch" style="background: {job.routedColor ?? '#84A98C'};"></span>
                  <strong>{job.routedEmail || job.routedAlias}</strong>
                </span>
              </div>
            {:else if job.status === 'error'}
              <div class="job-err">{job.errorMessage || 'Upload failed'}</div>
            {/if}
          </div>
        {/each}
      </div>
    {/if}
  </aside>
{/if}

<style>
  .upload-dock {
    position: fixed;
    right: 16px;
    bottom: calc(46px + env(safe-area-inset-bottom, 0px));
    width: min(380px, calc(100vw - 24px));
    background: var(--bg-surface);
    border: 1px solid var(--border-strong);
    border-radius: var(--radius-md);
    box-shadow: var(--shadow-panel);
    z-index: 80;
    overflow: hidden;
  }

  @media (max-width: 640px) {
    .upload-dock {
      left: 12px;
      right: 12px;
      width: auto;
    }
  }

  .dock-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 10px 12px;
    background: var(--bg-elevated);
    border-bottom: 1px solid var(--border-subtle);
  }

  .dock-toggle {
    background: none;
    border: 0;
    padding: 0;
    display: flex;
    align-items: center;
    gap: 8px;
    font-weight: 600;
    font-size: 13.5px;
    cursor: pointer;
    text-align: left;
  }

  .status-led {
    width: 9px;
    height: 9px;
    border-radius: 50%;
    background: var(--accent-sage);
  }

  .status-led.busy {
    background: var(--accent-terra);
  }

  .dock-actions {
    display: flex;
    align-items: center;
    gap: 4px;
  }

  .dock-list {
    max-height: 240px;
    overflow-y: auto;
    padding: 10px 12px;
    display: flex;
    flex-direction: column;
    gap: 10px;
  }

  .job-row {
    padding-bottom: 10px;
    border-bottom: 1px solid var(--border-subtle);
    display: flex;
    flex-direction: column;
    gap: 6px;
  }
  .job-row:last-child {
    border-bottom: 0;
    padding-bottom: 2px;
  }

  .job-top {
    display: flex;
    justify-content: space-between;
    gap: 10px;
    font-size: 13.5px;
  }

  .job-name {
    font-weight: 600;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .job-size {
    color: var(--ink-muted);
    font-size: 12px;
    flex-shrink: 0;
  }

  .progress-bar {
    height: 6px;
    background: #0e100f;
    border-radius: 3px;
    overflow: hidden;
  }

  .progress-fill {
    height: 100%;
    background: linear-gradient(90deg, var(--accent-terra), var(--accent-ochre));
    transition: width 0.15s ease;
  }

  .job-meta {
    font-size: 12px;
    color: var(--ink-secondary);
  }

  .job-routed {
    display: flex;
    align-items: center;
    gap: 7px;
    flex-wrap: wrap;
  }

  .ok-tag {
    font-size: 12.5px;
    font-weight: 600;
    color: #a4dfb0;
  }

  .job-err {
    font-size: 12.5px;
    color: #ffa2a2;
  }
</style>
