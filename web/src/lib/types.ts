export interface MeshStatus {
  detected: boolean
  ipv4: string[]
  ipv6: string[]
  interfaceName?: string
  tailscaleOnlyMode: boolean
  listenAddr: string
  suggestedBindFlag?: string
}

export interface BootstrapState {
  hasOwner: boolean
  authenticated: boolean
  username?: string
  csrfToken?: string
  hasOAuthConfig: boolean
  hasBuiltinOAuth?: boolean
  tailscale: MeshStatus
}

export interface DriveAccount {
  id: string
  googleAccountId: string
  email: string
  displayName: string
  alias: string
  color: string
  avatarUrl: string
  rootFolderId: string
  totalBytes: number | null
  usedBytes: number
  trashBytes: number
  availableBytes: number | null
  managedFiles: number
  managedBytes: number
  scopeMode: 'drive_metadata' | 'drive_file' | 'drive_full'
  status: string
  lastError: string
  lastSyncedAt: string | null
  sortPriority: number
  createdAt: string
}

export interface PoolSummary {
  accountCount: number
  totalBytes: number
  usedBytes: number
  availableBytes: number
  managedFiles: number
  managedBytes: number
  hasUnlimited: boolean
}

export interface RoutingPolicy {
  mode: 'most_available' | 'round_robin' | 'priority'
  roundRobinCursor: number
}

export interface FolderItem {
  id: string
  parentId: string | null
  name: string
  color: string
  fileCount: number
  driveFolderId?: string
  accountIds?: string[]
  accountColors?: string[]
  createdAt: string
  updatedAt: string
}

export interface FileItem {
  id: string
  accountId: string
  accountEmail: string
  accountAlias: string
  accountColor: string
  folderId: string | null
  folderName?: string
  driveFileId: string
  name: string
  mimeType: string
  sizeBytes: number
  checksum?: string
  webViewLink?: string
  origin?: 'tessera' | 'existing'
  trashed: boolean
  trashedAt?: string
  createdAt: string
  updatedAt: string
}

export interface OAuthConfigView {
  configured: boolean
  hasBuiltin: boolean
  usingBuiltin: boolean
  clientId: string
  hasClientSecret: boolean
  redirectUri: string
  scopeMode: 'drive_metadata' | 'drive_file' | 'drive_full'
  defaultRedirectUri: string
}

export interface ActivityLogItem {
  id: number
  action: string
  detail: string
  accountEmail: string
  createdAt: string
}

export interface UploadJob {
  id: string
  fileName: string
  sizeBytes: number
  progress: number
  status: 'queued' | 'uploading' | 'done' | 'error'
  routedAlias?: string
  routedEmail?: string
  routedColor?: string
  errorMessage?: string
}
