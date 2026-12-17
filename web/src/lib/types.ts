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
  allowSignup?: boolean
  authenticated: boolean
  username?: string
  userId?: string
  isAdmin?: boolean
  csrfToken?: string
  hasOAuthConfig: boolean
  hasBuiltinOAuth?: boolean
  version?: string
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
  syncing?: boolean
  syncStage?: string
  syncItemsFound?: number
  syncStartedAt?: string | null
}

export interface PoolSummary {
  accountCount: number
  totalBytes: number
  usedBytes: number
  availableBytes: number
  managedFiles: number
  managedBytes: number
  hasUnlimited: boolean
  syncingCount?: number
  anySyncing?: boolean
}

export interface RoutingPolicy {
  mode: 'most_available' | 'round_robin' | 'priority'
  roundRobinCursor: number
}

export interface FolderAccount {
  id: string
  email: string
  alias: string
  color: string
}

export interface FolderItem {
  id: string
  parentId: string | null
  name: string
  color: string
  fileCount: number
  totalFiles?: number
  totalBytes?: number
  directFiles?: number
  subfolderCount?: number
  driveFolderId?: string
  accountIds?: string[]
  accountColors?: string[]
  accounts?: FolderAccount[]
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

export interface TreeLevelResponse {
  parentFolderId: string
  folders: FolderItem[]
  files: FileItem[]
  breadcrumbs: FolderItem[]
  totalDirectFiles: number
  hasMoreFiles: boolean
  nextOffset: number
  totalActiveFiles: number
  totalTrashedFiles: number
  totalFolderCount: number
}

export interface FolderSearchHit {
  folder: FolderItem
  fullPath: string
  score: number
  namePositions?: number[]
}

export interface FileSearchHit {
  file: FileItem
  folderPath: string
  score: number
  namePositions?: number[]
  pathPositions?: number[]
}

export interface SearchResponse {
  query: string
  tookMs: number
  totalFileMatches: number
  totalFolderHits: number
  hasMoreFiles: boolean
  nextOffset: number
  folders: FolderSearchHit[]
  files: FileSearchHit[]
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

export interface SystemSettingsView {
  autoSyncEnabled: boolean
  autoSyncIntervalMinutes: number
  autoUpdateEnabled: boolean
  lastAutoSyncAt?: string
  nextAutoSyncAt?: string
  lastUpdateCheckAt?: string
  latestSeenVersion?: string
}

export interface UpdateStatusView {
  currentVersion: string
  latestVersion?: string
  releaseUrl?: string
  apkDownloadUrl?: string
  isAndroidApk?: boolean
  publishedAt?: string
  updateAvailable: boolean
  isDevBuild: boolean
  checking: boolean
  updating: boolean
  stage?: string
  lastCheckedAt?: string
  lastError?: string
}
