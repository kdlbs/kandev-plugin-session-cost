package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Cursor keeps no local transcript. Costs come from the usage cache that
// `tokscale cursor sync` downloads, so the plugin revalidates that cache.
const (
	cursorClient = "cursor"
	// cursorSyncFreshness is the age at which a hover revalidates the cache.
	cursorSyncFreshness = time.Minute
	// cursorSyncTimeout covers a first, full download of an account's history.
	cursorSyncTimeout = 2 * time.Minute

	cursorProblemLoginRequired = "login_required"
	cursorProblemSyncFailed    = "sync_failed"
)

type cursorSyncInfo struct {
	// SyncedAt is when the usage cache was last written.
	SyncedAt string `json:"synced_at,omitempty"`
	Syncing  bool   `json:"syncing,omitempty"`
	Problem  string `json:"problem,omitempty"`
}

// cursorSync allows one sync at a time. The zero value is ready to use.
type cursorSync struct {
	mu     sync.Mutex
	done   chan struct{}
	cancel context.CancelFunc
	// lastAttempt is when the latest sync started or ended.
	lastAttempt time.Time
	// succeededAt is when a sync last rewrote the cache.
	succeededAt time.Time
	// failedFrom is the cache time a failed sync left in place.
	failed     bool
	failedFrom time.Time
	closed     bool
}

// state reports whether a sync is running and when one last succeeded.
func (c *cursorSync) state() (bool, time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.done != nil, c.succeededAt
}

func (c *cursorSync) running() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.done != nil
}

func (c *cursorSync) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	if c.cancel != nil {
		c.cancel()
	}
}

// tokscaleConfigDir matches the directory tokscale and the source reader use.
func tokscaleConfigDir() string {
	if dir := os.Getenv("TOKSCALE_CONFIG_DIR"); filepath.IsAbs(dir) {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "tokscale")
}

func modTime(path string) time.Time {
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

// startCursorSync starts a background sync when the cache is stale, or when
// force is set, and reports the state the caller's cached read starts from. The
// returned channel closes when the running sync ends; it is nil when idle.
func (p *plugin) startCursorSync(cfg map[string]any, force bool) (cursorSyncInfo, <-chan struct{}) {
	dir := tokscaleConfigDir()
	usage := filepath.Join(dir, "cursor-cache", "usage.json")
	syncedAt := modTime(usage)
	info := cursorSyncInfo{}
	if !syncedAt.IsZero() {
		info.SyncedAt = syncedAt.UTC().Format(time.RFC3339)
	}
	// `cursor sync` exits 0 when logged out, so check before starting it.
	if modTime(filepath.Join(dir, "cursor-credentials.json")).IsZero() {
		info.Problem = cursorProblemLoginRequired
		return info, nil
	}

	c := &p.cursor
	c.mu.Lock()
	defer c.mu.Unlock()
	now := p.now()
	fresh := now.Sub(syncedAt) < cursorSyncFreshness || now.Sub(c.lastAttempt) < cursorSyncFreshness
	if c.done == nil && !c.closed && (force || !fresh) {
		command, _ := cfg[configKeyCommand].(string)
		cmd := resolveCommand(strings.TrimSpace(command), p.lookPath)
		ctx, cancel := context.WithTimeout(context.Background(), cursorSyncTimeout)
		c.done, c.cancel, c.lastAttempt = make(chan struct{}), cancel, now
		go p.runCursorSync(ctx, cancel, cmd, usage, syncedAt)
	}
	info.Syncing = c.done != nil
	if !info.Syncing && c.failed && syncedAt.Equal(c.failedFrom) {
		info.Problem = cursorProblemSyncFailed
	}
	return info, c.done
}

func (p *plugin) runCursorSync(ctx context.Context, cancel context.CancelFunc, cmd resolvedCommand, usage string, before time.Time) {
	defer cancel()
	args := append(append([]string(nil), cmd.Argv[1:]...), "cursor", "sync")
	// The output names the account, so it is never logged.
	_, err := p.run(ctx, cmd.Argv[0], args...)
	// A successful sync always rewrites the cache.
	failed := err != nil || modTime(usage).Equal(before)
	if failed {
		log.Print("session-cost cursor sync did not update the usage cache")
	} else {
		p.clearUsageEstimateScope("", "", "")
	}
	c := &p.cursor
	c.mu.Lock()
	defer c.mu.Unlock()
	// The retry cooldown counts from the end of a slow attempt.
	c.lastAttempt = p.now()
	c.failed, c.failedFrom = failed, before
	if !failed {
		c.succeededAt = c.lastAttempt
	}
	close(c.done)
	c.done, c.cancel = nil, nil
}

// cursorSyncForSession revalidates the cache when the session runs on Cursor.
// It returns nil for every other agent.
func (p *plugin) cursorSyncForSession(ctx context.Context, taskID, sessionID string, refresh bool) *cursorSyncInfo {
	if _, client := p.sessionSource(ctx, taskID, sessionID); client != cursorClient {
		return nil
	}
	info, _ := p.startCursorSync(p.config(ctx), refresh)
	return &info
}

// applyCursorSync marks a response pending while a sync runs, so the open
// popover polls until the revalidated cost arrives.
func applyCursorSync(response *sessionCostResponse, info *cursorSyncInfo) {
	if info == nil {
		return
	}
	copied := *info
	// A saved amount is dated by its own save time, not by the cache.
	if response.Saved {
		copied.SyncedAt = ""
	}
	response.CursorSync = &copied
	response.CostIsEstimate = response.Found
	if info.Syncing && response.ReportState == reportStateReady {
		response.ReportState = reportStatePending
	}
}

// waitCursorSync revalidates the cache before a background collection pass.
func (p *plugin) waitCursorSync(ctx context.Context) {
	_, done := p.startCursorSync(p.config(ctx), false)
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}
