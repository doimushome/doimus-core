package backup

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/doimus/backend/internal/registry"
)

const (
	tempArchivePrefix = ".scheduled-backup-"
	defaultRetryDelay = 15 * time.Minute
	maxUploadAttempts = 3
)

type ServiceConfig struct {
	Store         *registry.Store
	DBPath        string
	ConfigPath    string
	Version       string
	InstallDir    string
	PluginDataDir string
	DataDir       string
	HubTimezone   *time.Location
	Log           *slog.Logger
	Now           func() time.Time
	RetryDelay    time.Duration
}

type Service struct {
	cfg        ServiceConfig
	log        *slog.Logger
	now        func() time.Time
	retryDelay time.Duration

	mu      sync.Mutex
	running bool
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup

	stateMu sync.Mutex
}

func NewService(cfg ServiceConfig) *Service {
	s := &Service{cfg: cfg, log: cfg.Log, now: cfg.Now, retryDelay: cfg.RetryDelay}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.retryDelay <= 0 {
		s.retryDelay = defaultRetryDelay
	}
	s.ctx = context.Background()
	return s
}

func (s *Service) Start() {
	s.mu.Lock()
	if s.cancel != nil {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.ctx = ctx
	s.cancel = cancel
	s.mu.Unlock()

	s.cleanupStaleArchives()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.tick(ctx)
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.tick(ctx)
			}
		}
	}()
}

func (s *Service) Stop() {
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
}

func (s *Service) cleanupStaleArchives() {
	if s.cfg.DataDir == "" {
		return
	}
	matches, _ := filepath.Glob(filepath.Join(s.cfg.DataDir, tempArchivePrefix+"*"))
	for _, match := range matches {
		_ = os.Remove(match)
	}
}

func (s *Service) activeContext() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

func (s *Service) isRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

func (s *Service) startRun(ctx context.Context, trigger, slotKey string) bool {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return false
	}
	s.running = true
	s.mu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			s.running = false
			s.mu.Unlock()
		}()
		s.executeRun(ctx, trigger, slotKey)
	}()
	return true
}

func (s *Service) tick(ctx context.Context) {
	cfg, err := LoadScheduleConfig(s.cfg.Store)
	if err != nil {
		s.log.Warn("backup schedule: read config failed", "error", err)
		return
	}
	if !cfg.Enabled {
		return
	}
	if err := cfg.Validate(); err != nil {
		s.log.Warn("backup schedule: invalid config", "error", err)
		return
	}
	loc, err := ResolveScheduleLocation(cfg, s.cfg.HubTimezone)
	if err != nil {
		s.log.Warn("backup schedule: invalid timezone", "error", err)
		return
	}
	latest, ok := LatestScheduleSlot(s.now(), loc, cfg)
	if !ok {
		return
	}

	s.stateMu.Lock()
	state, err := LoadRunState(s.cfg.Store)
	if err != nil {
		s.stateMu.Unlock()
		s.log.Warn("backup schedule: read state failed", "error", err)
		return
	}
	if state.LastSlotKey == "" {
		state.LastSlotKey = latest.Key
		if err := SaveRunState(s.cfg.Store, state); err != nil {
			s.log.Warn("backup schedule: save seeded state failed", "error", err)
		}
		s.stateMu.Unlock()
		return
	}
	if state.LastSlotKey == latest.Key {
		s.stateMu.Unlock()
		return
	}
	s.stateMu.Unlock()

	if s.isRunning() {
		return
	}
	if !s.startRun(ctx, "scheduled", latest.Key) {
		return
	}
}

func (s *Service) executeRun(ctx context.Context, trigger, slotKey string) {
	s.log.Info("backup run started", "trigger", trigger)

	cfg, err := LoadScheduleConfig(s.cfg.Store)
	if err != nil {
		s.recordFailure(slotKey, "", "", err.Error())
		return
	}
	if err := cfg.Validate(); err != nil {
		s.recordFailure(slotKey, cfg.Destination, cfg.Mode, err.Error())
		return
	}
	dest, err := destinationFor(cfg.Destination)
	if err != nil {
		s.recordFailure(slotKey, cfg.Destination, cfg.Mode, err.Error())
		return
	}

	now := s.now().UTC()
	stamp := now.Format("20060102-150405")
	filename := fmt.Sprintf("doimus-backup-%s.doimus", stamp)
	if cfg.Mode == "migration" {
		filename = fmt.Sprintf("doimus-backup-%s-migration.doimus", stamp)
	}

	tmp, err := os.CreateTemp(s.cfg.DataDir, tempArchivePrefix+"*")
	if err != nil {
		s.recordFailure(slotKey, cfg.Destination, cfg.Mode, fmt.Sprintf("create backup archive: %v", err))
		return
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if err := Write(tmp, s.cfg.DBPath, s.cfg.ConfigPath, s.cfg.Version, s.cfg.Store.Backup, cfg.Mode, cfg.Passphrase, s.cfg.InstallDir, s.cfg.PluginDataDir); err != nil {
		_ = tmp.Close()
		s.recordFailure(slotKey, cfg.Destination, cfg.Mode, fmt.Sprintf("build backup archive: %v", err))
		return
	}
	if err := tmp.Close(); err != nil {
		s.recordFailure(slotKey, cfg.Destination, cfg.Mode, fmt.Sprintf("close backup archive: %v", err))
		return
	}
	info, err := os.Stat(tmpPath)
	if err != nil {
		s.recordFailure(slotKey, cfg.Destination, cfg.Mode, fmt.Sprintf("stat backup archive: %v", err))
		return
	}
	size := info.Size()

	var lastErr error
	for attempt := 1; attempt <= maxUploadAttempts; attempt++ {
		if err := dest.Upload(ctx, cfg, tmpPath, filename, size); err == nil {
			lastErr = nil
			break
		} else {
			lastErr = err
			s.log.Warn("backup upload attempt failed",
				"attempt", attempt,
				"destination", cfg.Destination,
				"error", err,
			)
		}
		if ctx.Err() != nil {
			return
		}
		if attempt < maxUploadAttempts && !waitRetry(ctx, s.retryDelay) {
			return
		}
	}
	if lastErr != nil {
		s.recordFailure(slotKey, cfg.Destination, cfg.Mode, lastErr.Error())
		return
	}

	if deleted, err := dest.Prune(ctx, cfg, cfg.Retention); err != nil {
		s.log.Warn("backup retention cleanup failed", "error", err)
	} else if deleted > 0 {
		s.log.Info("backup retention removed old backups", "count", deleted)
	}

	completedAt := s.now().UTC().Format(time.RFC3339)
	s.updateState(func(state *RunState) {
		if slotKey != "" {
			state.LastSlotKey = slotKey
		}
		state.LastRunAt = completedAt
		state.LastStatus = "ok"
		state.LastError = ""
		state.LastFilename = filename
		state.LastSize = size
		state.LastDestination = dest.Label()
		state.LastMode = cfg.Mode
	})
	s.log.Info("backup uploaded",
		"destination", dest.Label(),
		"filename", filename,
		"size", size,
	)
}

func (s *Service) recordFailure(slotKey, destination, mode, message string) {
	s.log.Error("backup failed", "error", message)
	s.updateState(func(state *RunState) {
		if slotKey != "" {
			state.LastSlotKey = slotKey
		}
		state.LastRunAt = s.now().UTC().Format(time.RFC3339)
		state.LastStatus = "error"
		state.LastError = message
		if destination != "" {
			if dest, err := destinationFor(destination); err == nil {
				state.LastDestination = dest.Label()
			} else {
				state.LastDestination = destination
			}
		}
		if mode != "" {
			state.LastMode = mode
		}
	})
}

func (s *Service) updateState(update func(*RunState)) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := LoadRunState(s.cfg.Store)
	if err != nil {
		s.log.Warn("read backup state failed", "error", err)
		return
	}
	update(&state)
	if err := SaveRunState(s.cfg.Store, state); err != nil {
		s.log.Warn("save backup state failed", "error", err)
	}
}

func (s *Service) View() (ScheduleResponse, error) {
	cfg, err := LoadScheduleConfig(s.cfg.Store)
	if err != nil {
		return ScheduleResponse{}, err
	}
	state, err := LoadRunState(s.cfg.Store)
	if err != nil {
		return ScheduleResponse{}, err
	}
	status := ScheduleStatus{
		Running:         s.isRunning(),
		LastRunAt:       state.LastRunAt,
		LastStatus:      state.LastStatus,
		LastError:       state.LastError,
		LastFilename:    state.LastFilename,
		LastSize:        state.LastSize,
		LastDestination: state.LastDestination,
		LastMode:        state.LastMode,
	}
	if loc, err := ResolveScheduleLocation(cfg, s.cfg.HubTimezone); err == nil {
		if next, ok := NextScheduleSlot(s.now(), loc, cfg); ok {
			status.NextRunAt = next.RunAt.Format(time.RFC3339)
		}
	}
	return ScheduleResponse{Config: cfg.Redacted(), Status: status}, nil
}

func (s *Service) UpdateConfig(incoming ScheduleConfig) (ScheduleResponse, error) {
	existing, err := LoadScheduleConfig(s.cfg.Store)
	if err != nil {
		return ScheduleResponse{}, err
	}
	merged := mergeConfigSecrets(incoming, existing)
	if err := merged.Validate(); err != nil {
		return ScheduleResponse{}, err
	}
	if err := SaveScheduleConfig(s.cfg.Store, merged); err != nil {
		return ScheduleResponse{}, err
	}
	loc, err := ResolveScheduleLocation(merged, s.cfg.HubTimezone)
	if err == nil {
		if latest, ok := LatestScheduleSlot(s.now(), loc, merged); ok {
			s.updateState(func(state *RunState) {
				state.LastSlotKey = latest.Key
			})
		}
	}
	return s.View()
}

func (s *Service) RunNow() (bool, string, error) {
	cfg, err := LoadScheduleConfig(s.cfg.Store)
	if err != nil {
		return false, "", err
	}
	if err := cfg.Validate(); err != nil {
		return false, err.Error(), nil
	}
	if s.isRunning() {
		return false, "A backup is already running.", nil
	}
	if !s.startRun(s.activeContext(), "manual", "") {
		return false, "A backup is already running.", nil
	}
	return true, "Backup started.", nil
}

func (s *Service) TestDestination(ctx context.Context) (string, error) {
	cfg, err := LoadScheduleConfig(s.cfg.Store)
	if err != nil {
		return "", err
	}
	if err := cfg.Validate(); err != nil {
		return "", err
	}
	dest, err := destinationFor(cfg.Destination)
	if err != nil {
		return "", err
	}
	if err := dest.Test(ctx, cfg); err != nil {
		return "", err
	}
	return fmt.Sprintf("Connected to %s.", dest.Label()), nil
}

func waitRetry(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
