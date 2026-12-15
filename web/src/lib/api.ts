import type { FileItem, FolderItem } from './types'

let csrfToken = ''

export function setCSRFToken(token: string) {
  csrfToken = token
}

export function getCSRFToken(): string {
  return csrfToken
}

export async function apiRequest<T>(path: string, init: RequestInit = {}): Promise<T> {
  const headers = new Headers(init.headers)
  const method = (init.method || 'GET').toUpperCase()

  if (method !== 'GET' && method !== 'HEAD' && csrfToken) {
    headers.set('X-Tessera-CSRF', csrfToken)
  }
  if (init.body && !(init.body instanceof FormData) && !headers.has('Content-Type')) {
    headers.set('Content-Type', 'application/json')
  }

  const res = await fetch(path, {
    ...init,
    headers,
    credentials: 'same-origin',
  })

  if (!res.ok) {
    const payload = await res.json().catch(() => ({ message: res.statusText }))
    throw new Error(payload.message || `Request failed (${res.status})`)
  }
  return res.json() as Promise<T>
}

// uploadFileWithProgress streams a File via multipart/form-data XHR to report live byte progress.
export function uploadFileWithProgress(
  file: File,
  opts: { folderId?: string | null; targetAccountId?: string | null },
  onProgress: (percent: number) => void
): Promise<FileItem> {
  return new Promise((resolve, reject) => {
    const params = new URLSearchParams()
    params.set('size', String(file.size))
    if (opts.folderId) params.set('folderId', opts.folderId)
    if (opts.targetAccountId) params.set('targetAccountId', opts.targetAccountId)

    const xhr = new XMLHttpRequest()
    xhr.open('POST', `/api/files/upload?${params.toString()}`, true)
    xhr.withCredentials = true
    if (csrfToken) {
      xhr.setRequestHeader('X-Tessera-CSRF', csrfToken)
    }

    xhr.upload.onprogress = (ev) => {
      if (ev.lengthComputable && ev.total > 0) {
        onProgress(Math.min(99, Math.round((ev.loaded / ev.total) * 100)))
      }
    }

    xhr.onload = () => {
      try {
        const body = JSON.parse(xhr.responseText || '{}')
        if (xhr.status >= 200 && xhr.status < 300 && body.file) {
          onProgress(100)
          resolve(body.file as FileItem)
        } else {
          reject(new Error(body.message || `Upload failed (${xhr.status})`))
        }
      } catch {
        reject(new Error(`Upload failed (${xhr.status})`))
      }
    }

    xhr.onerror = () => reject(new Error('Network error while streaming upload'))
    xhr.onabort = () => reject(new Error('Upload cancelled'))

    const form = new FormData()
    form.append('file', file, file.name)
    xhr.send(form)
  })
}

export function formatBytes(bytes: number | null | undefined): string {
  if (bytes === null || bytes === undefined) return 'Unlimited'
  if (!Number.isFinite(bytes) || bytes < 0) return '--'
  if (bytes === 0) return '0 B'
  const units = ['B', 'KB', 'MB', 'GB', 'TB']
  const idx = Math.min(Math.floor(Math.log(bytes) / Math.log(1024)), units.length - 1)
  const val = bytes / Math.pow(1024, idx)
  return `${val.toFixed(idx === 0 ? 0 : val >= 100 ? 0 : 1)} ${units[idx]}`
}

export function formatShortDate(iso: string): string {
  try {
    return new Intl.DateTimeFormat('en', {
      month: 'short',
      day: 'numeric',
      hour: '2-digit',
      minute: '2-digit',
    }).format(new Date(iso))
  } catch {
    return iso
  }
}

export function driveUrlForFile(f: Pick<FileItem, 'webViewLink' | 'driveFileId'>): string {
  if (f.webViewLink) return f.webViewLink
  if (f.driveFileId) return `https://drive.google.com/file/d/${encodeURIComponent(f.driveFileId)}/view`
  return ''
}

export function driveUrlForFolder(fo: Pick<FolderItem, 'driveFolderId'>): string {
  if (fo.driveFolderId) return `https://drive.google.com/drive/folders/${encodeURIComponent(fo.driveFolderId)}`
  return ''
}

export function canPreviewInline(f: Pick<FileItem, 'origin' | 'mimeType'>): boolean {
  if (f.origin === 'existing') return false
  const m = f.mimeType.toLowerCase()
  return (
    ['image/jpeg', 'image/png', 'image/gif', 'image/webp', 'image/avif', 'image/bmp'].includes(m) ||
    m === 'application/vnd.google-apps.drawing' ||
    m.startsWith('video/') ||
    m.startsWith('audio/') ||
    m === 'application/pdf' ||
    m === 'application/vnd.google-apps.document' ||
    m === 'application/vnd.google-apps.spreadsheet' ||
    m === 'application/vnd.google-apps.presentation' ||
    m === 'text/plain'
  )
}

export const TILE_COLORS = [
  '#E06D53',
  '#3CAEA3',
  '#E6AF2E',
  '#4A7CFF',
  '#84A98C',
  '#B56576',
  '#D48C46',
  '#5B8E7D',
]
