package server

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

type systemSettingsView struct {
	AutoSyncEnabled     bool       `json:"autoSyncEnabled"`
	AutoSyncIntervalMin int        `json:"autoSyncIntervalMinutes"`
	AutoUpdateEnabled   bool       `json:"autoUpdateEnabled"`
	LastAutoSyncAt      *time.Time `json:"lastAutoSyncAt,omitempty"`
	NextAutoSyncAt      *time.Time `json:"nextAutoSyncAt,omitempty"`
	LastUpdateCheckAt   *time.Time `json:"lastUpdateCheckAt,omitempty"`
	LatestSeenVersion   string     `json:"latestSeenVersion,omitempty"`
}

func (ws *userWorkspace) buildSystemSettingsPayload(ctx context.Context) (map[string]any, error) {
	cfg, err := ws.store.GetSystemSettings(ctx)
	if err != nil {
		return nil, err
	}

	autoUpdateEn := cfg.AutoUpdateEnabled
	if !ws.isAdmin {
		autoUpdateEn = false
	}

	ws.schedMu.Lock()
	var nextSync *time.Time
	if cfg.AutoSyncEnabled && ws.nextAutoSyncAt != nil {
		t := *ws.nextAutoSyncAt
		nextSync = &t
	}
	ws.schedMu.Unlock()

	view := systemSettingsView{
		AutoSyncEnabled:     cfg.AutoSyncEnabled,
		AutoSyncIntervalMin: cfg.AutoSyncIntervalMin,
		AutoUpdateEnabled:   autoUpdateEn,
		LastAutoSyncAt:      cfg.LastAutoSyncAt,
		NextAutoSyncAt:      nextSync,
		LastUpdateCheckAt:   cfg.LastUpdateCheckAt,
		LatestSeenVersion:   cfg.LatestSeenVersion,
	}

	return map[string]any{
		"settings": view,
		"update":   ws.srv.updater.Status(),
		"isAdmin":  ws.isAdmin,
	}, nil
}

func (s *Server) handleGetSystemSettings(w http.ResponseWriter, r *http.Request) {
	ws := s.workspaceFromCtx(r.Context())
	payload, err := ws.buildSystemSettingsPayload(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to load system settings.")
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleSaveSystemSettings(w http.ResponseWriter, r *http.Request) {
	ws := s.workspaceFromCtx(r.Context())
	var req struct {
		AutoSyncEnabled     bool `json:"autoSyncEnabled"`
		AutoSyncIntervalMin int  `json:"autoSyncIntervalMinutes"`
		AutoUpdateEnabled   bool `json:"autoUpdateEnabled"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_JSON", "Invalid JSON payload.")
		return
	}
	if req.AutoSyncIntervalMin == 0 {
		req.AutoSyncIntervalMin = 60
	}
	if req.AutoSyncIntervalMin < 5 || req.AutoSyncIntervalMin > 10080 {
		writeErr(w, http.StatusBadRequest, "INVALID_INTERVAL", "Auto-sync interval must be between 5 minutes and 7 days (10080 minutes).")
		return
	}

	autoUpdateToSave := false
	if ws.isAdmin {
		autoUpdateToSave = req.AutoUpdateEnabled
	}

	saved, err := ws.store.SaveSystemSettings(r.Context(), req.AutoSyncEnabled, req.AutoSyncIntervalMin, autoUpdateToSave)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to save system settings.")
		return
	}

	ws.wakeAutoSync()
	if ws.isAdmin && saved.AutoUpdateEnabled && s.updater.Status().UpdateAvailable {
		s.wakeAutoUpdate()
	}

	syncDesc := "disabled"
	if saved.AutoSyncEnabled {
		syncDesc = fmt.Sprintf("every %d min", saved.AutoSyncIntervalMin)
	}
	if ws.isAdmin {
		updDesc := "disabled"
		if saved.AutoUpdateEnabled {
			updDesc = "enabled"
		}
		_ = ws.store.LogActivity(r.Context(), "SETTINGS_UPDATED", fmt.Sprintf("Auto-sync: %s · Background auto-update: %s", syncDesc, updDesc), "")
	} else {
		_ = ws.store.LogActivity(r.Context(), "SETTINGS_UPDATED", fmt.Sprintf("Auto-sync: %s", syncDesc), "")
	}

	// Wait briefly for scheduler goroutine to recompute nextAutoSyncAt so UI gets fresh timestamp immediately
	time.Sleep(5 * time.Millisecond)

	payload, err := ws.buildSystemSettingsPayload(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to reload system settings.")
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleCheckForUpdates(w http.ResponseWriter, r *http.Request) {
	ws := s.workspaceFromCtx(r.Context())
	if !ws.isAdmin {
		writeErr(w, http.StatusForbidden, "ADMIN_REQUIRED", "Only the server administrator can manage binary updates.")
		return
	}

	st, err := s.updater.CheckLatest(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, "UPDATE_CHECK_FAILED", err.Error())
		return
	}

	// If background auto-update is enabled and a newer release was just discovered, trigger installation in background
	if cfg, cErr := ws.store.GetSystemSettings(r.Context()); cErr == nil && cfg.AutoUpdateEnabled && st.UpdateAvailable {
		s.wakeAutoUpdate()
	}

	payload, _ := ws.buildSystemSettingsPayload(r.Context())
	if payload == nil {
		payload = map[string]any{"update": st, "isAdmin": ws.isAdmin}
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleApplyUpdate(w http.ResponseWriter, r *http.Request) {
	ws := s.workspaceFromCtx(r.Context())
	if !ws.isAdmin {
		writeErr(w, http.StatusForbidden, "ADMIN_REQUIRED", "Only the server administrator can install binary updates.")
		return
	}

	cur := s.updater.Status()
	if cur.Updating {
		writeJSON(w, http.StatusAccepted, map[string]any{
			"status": "updating",
			"update": cur,
		})
		return
	}

	go func() {
		applied, newVer, err := s.updater.ApplyLatest(s.bgCtx, true)
		if err != nil && s.bgCtx.Err() == nil {
			if adminSt := s.tenants.AdminStore(); adminSt != nil {
				_ = adminSt.LogActivity(context.Background(), "UPDATE_FAILED", err.Error(), "")
			}
			return
		}
		_ = applied
		_ = newVer
	}()

	// Give the background goroutine a moment to mark Updating=true for immediate UI state consistency
	time.Sleep(10 * time.Millisecond)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"status": "updating",
		"update": s.updater.Status(),
	})
}

func (ws *userWorkspace) wakeAutoSync() {
	select {
	case ws.autoSyncWakeCh <- struct{}{}:
	default:
	}
}

func (s *Server) wakeAutoUpdate() {
	select {
	case s.autoUpdateWakeCh <- struct{}{}:
	default:
	}
}

func (s *Server) isIdleForSelfUpdate() bool {
	if s.activeUploads.Load() > 0 {
		return false
	}
	return !s.tenants.AnyActiveSyncs()
}

func (ws *userWorkspace) runAutoSyncLoop(ctx context.Context) {
	defer ws.wsWg.Done()

	tickUnit := ws.srv.cfg.AutoSyncTickUnit
	if tickUnit <= 0 {
		tickUnit = time.Minute
	}

	for {
		if ctx.Err() != nil {
			return
		}

		cfg, err := ws.store.GetSystemSettings(ctx)
		if err != nil || !cfg.AutoSyncEnabled {
			ws.schedMu.Lock()
			ws.nextAutoSyncAt = nil
			ws.schedMu.Unlock()

			select {
			case <-ctx.Done():
				return
			case <-ws.autoSyncWakeCh:
				continue
			}
		}

		interval := time.Duration(cfg.AutoSyncIntervalMin) * tickUnit
		if interval <= 0 {
			interval = 60 * tickUnit
		}

		now := time.Now().UTC()
		var waitDur time.Duration
		if cfg.LastAutoSyncAt != nil {
			due := cfg.LastAutoSyncAt.Add(interval)
			if due.After(now) {
				waitDur = due.Sub(now)
			} else {
				// Overdue since last run: give a tiny grace delay after boot before syncing
				grace := 5 * time.Second
				if interval < grace {
					grace = interval
				}
				waitDur = grace
			}
		} else {
			waitDur = interval
		}

		nextAt := now.Add(waitDur)
		ws.schedMu.Lock()
		ws.nextAutoSyncAt = &nextAt
		ws.schedMu.Unlock()

		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-ws.autoSyncWakeCh:
			timer.Stop()
			continue
		case <-timer.C:
		}

		// Re-verify still enabled before running
		latestCfg, err := ws.store.GetSystemSettings(ctx)
		if err != nil || !latestCfg.AutoSyncEnabled {
			continue
		}

		ranAt := time.Now().UTC()
		_ = ws.store.RecordAutoSyncRun(ctx, ranAt)
		_, _ = ws.PullCloudVaultSnapshot(ctx, "")

		accounts, err := ws.store.ListDriveAccounts(ctx)
		if err != nil || len(accounts) == 0 {
			continue
		}
		started := 0
		for _, acc := range accounts {
			if acc.Status == "active" {
				ws.startAccountSync(acc.ID)
				started++
			}
		}
		if started > 0 {
			_ = ws.store.LogActivity(ctx, "AUTO_SYNC", fmt.Sprintf("Scheduled background sync started for %d Google Drive account(s)", started), "")
		}
	}
}

func (s *Server) runAutoUpdateLoop(ctx context.Context) {
	defer s.bgWg.Done()

	initDelay := s.cfg.UpdateInitialDelay
	if initDelay <= 0 {
		initDelay = 20 * time.Second
	}
	checkInterval := s.cfg.UpdateCheckInterval
	if checkInterval <= 0 {
		checkInterval = 6 * time.Hour
	}

	initTimer := time.NewTimer(initDelay)
	select {
	case <-ctx.Done():
		initTimer.Stop()
		return
	case <-s.autoUpdateWakeCh:
		initTimer.Stop()
	case <-initTimer.C:
	}

	for {
		if ctx.Err() != nil {
			return
		}

		st, err := s.updater.CheckLatest(ctx)
		if err == nil && st.UpdateAvailable && !st.IsAndroidAPK {
			if adminSt := s.tenants.AdminStore(); adminSt != nil {
				if cfg, cErr := adminSt.GetSystemSettings(ctx); cErr == nil && cfg.AutoUpdateEnabled {
					if _, _, applyErr := s.updater.ApplyLatest(ctx, false); applyErr != nil && ctx.Err() == nil {
						_ = adminSt.LogActivity(context.Background(), "UPDATE_FAILED", applyErr.Error(), "")
					}
				}
			}
		}

		timer := time.NewTimer(checkInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.autoUpdateWakeCh:
			timer.Stop()
			continue
		case <-timer.C:
		}
	}
}
