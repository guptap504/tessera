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

func (s *Server) buildSystemSettingsPayload(ctx context.Context) (map[string]any, error) {
	cfg, err := s.store.GetSystemSettings(ctx)
	if err != nil {
		return nil, err
	}

	s.schedMu.Lock()
	var nextSync *time.Time
	if cfg.AutoSyncEnabled && s.nextAutoSyncAt != nil {
		t := *s.nextAutoSyncAt
		nextSync = &t
	}
	s.schedMu.Unlock()

	view := systemSettingsView{
		AutoSyncEnabled:     cfg.AutoSyncEnabled,
		AutoSyncIntervalMin: cfg.AutoSyncIntervalMin,
		AutoUpdateEnabled:   cfg.AutoUpdateEnabled,
		LastAutoSyncAt:      cfg.LastAutoSyncAt,
		NextAutoSyncAt:      nextSync,
		LastUpdateCheckAt:   cfg.LastUpdateCheckAt,
		LatestSeenVersion:   cfg.LatestSeenVersion,
	}

	return map[string]any{
		"settings": view,
		"update":   s.updater.Status(),
	}, nil
}

func (s *Server) handleGetSystemSettings(w http.ResponseWriter, r *http.Request) {
	payload, err := s.buildSystemSettingsPayload(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to load system settings.")
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleSaveSystemSettings(w http.ResponseWriter, r *http.Request) {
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

	saved, err := s.store.SaveSystemSettings(r.Context(), req.AutoSyncEnabled, req.AutoSyncIntervalMin, req.AutoUpdateEnabled)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to save system settings.")
		return
	}

	s.wakeAutoSync()
	if saved.AutoUpdateEnabled && s.updater.Status().UpdateAvailable {
		s.wakeAutoUpdate()
	}

	syncDesc := "disabled"
	if saved.AutoSyncEnabled {
		syncDesc = fmt.Sprintf("every %d min", saved.AutoSyncIntervalMin)
	}
	updDesc := "disabled"
	if saved.AutoUpdateEnabled {
		updDesc = "enabled"
	}
	_ = s.store.LogActivity(r.Context(), "SETTINGS_UPDATED", fmt.Sprintf("Auto-sync: %s · Background auto-update: %s", syncDesc, updDesc), "")

	// Wait briefly for scheduler goroutine to recompute nextAutoSyncAt so UI gets fresh timestamp immediately
	time.Sleep(5 * time.Millisecond)

	payload, err := s.buildSystemSettingsPayload(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "DB_ERROR", "Failed to reload system settings.")
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleCheckForUpdates(w http.ResponseWriter, r *http.Request) {
	st, err := s.updater.CheckLatest(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, "UPDATE_CHECK_FAILED", err.Error())
		return
	}

	// If background auto-update is enabled and a newer release was just discovered, trigger installation in background
	if cfg, cErr := s.store.GetSystemSettings(r.Context()); cErr == nil && cfg.AutoUpdateEnabled && st.UpdateAvailable {
		s.wakeAutoUpdate()
	}

	payload, _ := s.buildSystemSettingsPayload(r.Context())
	if payload == nil {
		payload = map[string]any{"update": st}
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleApplyUpdate(w http.ResponseWriter, r *http.Request) {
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
			_ = s.store.LogActivity(context.Background(), "UPDATE_FAILED", err.Error(), "")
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

func (s *Server) wakeAutoSync() {
	select {
	case s.autoSyncWakeCh <- struct{}{}:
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
	s.syncMu.Lock()
	busy := len(s.syncStates) > 0
	s.syncMu.Unlock()
	return !busy
}

func (s *Server) runAutoSyncLoop(ctx context.Context) {
	defer s.bgWg.Done()

	tickUnit := s.cfg.AutoSyncTickUnit
	if tickUnit <= 0 {
		tickUnit = time.Minute
	}

	for {
		if ctx.Err() != nil {
			return
		}

		cfg, err := s.store.GetSystemSettings(ctx)
		if err != nil || !cfg.AutoSyncEnabled {
			s.schedMu.Lock()
			s.nextAutoSyncAt = nil
			s.schedMu.Unlock()

			select {
			case <-ctx.Done():
				return
			case <-s.autoSyncWakeCh:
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
		s.schedMu.Lock()
		s.nextAutoSyncAt = &nextAt
		s.schedMu.Unlock()

		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.autoSyncWakeCh:
			timer.Stop()
			continue
		case <-timer.C:
		}

		// Re-verify still enabled before running
		latestCfg, err := s.store.GetSystemSettings(ctx)
		if err != nil || !latestCfg.AutoSyncEnabled {
			continue
		}

		ranAt := time.Now().UTC()
		_ = s.store.RecordAutoSyncRun(ctx, ranAt)

		accounts, err := s.store.ListDriveAccounts(ctx)
		if err != nil || len(accounts) == 0 {
			continue
		}
		started := 0
		for _, acc := range accounts {
			if acc.Status == "active" {
				s.startAccountSync(acc.ID)
				started++
			}
		}
		if started > 0 {
			_ = s.store.LogActivity(ctx, "AUTO_SYNC", fmt.Sprintf("Scheduled background sync started for %d Google Drive account(s)", started), "")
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
		if err == nil && st.UpdateAvailable {
			if cfg, cErr := s.store.GetSystemSettings(ctx); cErr == nil && cfg.AutoUpdateEnabled {
				if _, _, applyErr := s.updater.ApplyLatest(ctx, false); applyErr != nil && ctx.Err() == nil {
					_ = s.store.LogActivity(context.Background(), "UPDATE_FAILED", applyErr.Error(), "")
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
