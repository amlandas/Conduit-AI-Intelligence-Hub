package kbservice

// Sync on use (phase 1, B9).
//
// v2 marked sources "watch" by default and then watched nothing, so the index
// went stale until someone ran `conduit kb sync`. Conduit has no background
// process on purpose, and the index only needs to be fresh when an AI tool
// asks. So the MCP server checks for changed files when it starts and when a
// tool is called, never making the call wait:
//
//   - a check runs at most once per interval (kb.sync_interval, default 60s);
//   - a check stats files and reads only those whose size or modified time
//     changed, and re-embeds only passages whose text changed;
//   - only sources whose sync mode is auto (or v2's "watch") are checked;
//     manual sources are left alone;
//   - a lock file makes sure one process syncs at a time; others skip the
//     check and keep serving, and a check another process finished moments
//     ago is not repeated.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const (
	syncLockName  = "sync-on-use.lock"
	syncStampName = "sync-on-use.json"

	// staleLock: a lock file not refreshed for this long is left over from a
	// process that died mid-sync, and is taken over. A live holder refreshes
	// it every lockRefresh, and a check is bounded by syncTimeout, so a live
	// lock can never look stale.
	staleLock   = 20 * time.Minute
	lockRefresh = time.Minute

	// recentOther: a check another process finished this recently is not
	// repeated, whatever the interval. It is what makes two MCP servers that
	// are called at the same moment run one sync between them.
	recentOther = 3 * time.Second

	// syncTimeout bounds one check.
	syncTimeout = 15 * time.Minute
)

// AutoSyncer runs sync-on-use checks for one Service.
type AutoSyncer struct {
	svc      *Service
	interval time.Duration
	id       string

	mu      sync.Mutex
	running bool
	last    time.Time
	wg      sync.WaitGroup

	runs atomic.Int64
	errs atomic.Int64

	// base is cancelled by Stop, which aborts a running check: an
	// interrupted sync rolls back its current document and resumes on the
	// next check.
	base   context.Context
	cancel context.CancelFunc
}

// NewAutoSyncer returns a syncer that checks at most once per interval. An
// interval of 0 checks on every Touch; a negative interval never checks.
func (s *Service) NewAutoSyncer(interval time.Duration) *AutoSyncer {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	base, cancel := context.WithCancel(context.Background())
	return &AutoSyncer{svc: s, interval: interval, id: hex.EncodeToString(b), base: base, cancel: cancel}
}

// Stop cancels a running check and prevents new ones, then waits for the
// running one to unwind.
func (a *AutoSyncer) Stop() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.interval = -1
	a.mu.Unlock()
	a.cancel()
	a.wg.Wait()
}

// Touch starts a check in the background if one is due. It never blocks on
// the check itself.
func (a *AutoSyncer) Touch() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.interval < 0 || a.running {
		return
	}
	if !a.last.IsZero() && a.interval > 0 && time.Since(a.last) < a.interval {
		return
	}
	a.running = true
	a.last = time.Now()
	a.wg.Add(1)
	go a.run()
}

// Wait blocks until any running check has finished (tests, shutdown).
func (a *AutoSyncer) Wait() {
	if a != nil {
		a.wg.Wait()
	}
}

// Runs is how many checks this syncer actually ran (not skipped).
func (a *AutoSyncer) Runs() int { return int(a.runs.Load()) }

// Errors is how many checks failed.
func (a *AutoSyncer) Errors() int { return int(a.errs.Load()) }

func (a *AutoSyncer) run() {
	defer a.wg.Done()
	defer func() {
		a.mu.Lock()
		a.running = false
		a.mu.Unlock()
	}()

	dir := a.svc.syncDir
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		a.errs.Add(1)
		return
	}
	if a.otherProcessJustSynced(dir) {
		return
	}
	release, ok := acquireLock(filepath.Join(dir, syncLockName), a.id)
	if !ok {
		return // another process is syncing; keep serving
	}
	defer release()
	// Re-check under the lock: the holder before us may have just finished.
	if a.otherProcessJustSynced(dir) {
		return
	}

	a.runs.Add(1)
	ctx, cancel := context.WithTimeout(a.base, syncTimeout)
	defer cancel()
	report, err := a.svc.source.AutoSync(ctx)
	if err != nil {
		a.errs.Add(1)
		a.svc.logger.Debug().Err(err).Msg("sync on use failed")
		// No stamp: other processes must not skip a check that did not
		// finish.
		return
	} else if report.Added+report.Updated+report.Deleted > 0 {
		a.svc.logger.Debug().
			Int("added", report.Added).Int("updated", report.Updated).Int("deleted", report.Deleted).
			Msg("sync on use refreshed the index")
	}
	a.writeStamp(dir)
}

type syncStamp struct {
	By   string    `json:"by"`
	Done time.Time `json:"done"`
}

func (a *AutoSyncer) writeStamp(dir string) {
	b, _ := json.Marshal(syncStamp{By: a.id, Done: time.Now().UTC()})
	tmp := filepath.Join(dir, syncStampName+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		_ = os.Rename(tmp, filepath.Join(dir, syncStampName))
	}
}

func (a *AutoSyncer) otherProcessJustSynced(dir string) bool {
	b, err := os.ReadFile(filepath.Join(dir, syncStampName))
	if err != nil {
		return false
	}
	var st syncStamp
	if json.Unmarshal(b, &st) != nil || st.By == a.id {
		return false
	}
	window := recentOther
	if a.interval > window {
		window = a.interval
	}
	return time.Since(st.Done) < window
}

// acquireLock creates the lock file exclusively, writing owner into it. A
// lock not refreshed for staleLock is taken over once. While held, the lock's
// modified time is refreshed every lockRefresh. The release function removes
// the file only if it still names this owner, so a holder never deletes a
// lock that another process took over.
func acquireLock(path, owner string) (func(), bool) {
	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = f.WriteString(owner)
			_ = f.Close()
			stop := make(chan struct{})
			go func() {
				t := time.NewTicker(lockRefresh)
				defer t.Stop()
				for {
					select {
					case <-stop:
						return
					case now := <-t.C:
						if b, err := os.ReadFile(path); err == nil && string(b) == owner {
							_ = os.Chtimes(path, now, now)
						}
					}
				}
			}()
			return func() {
				close(stop)
				if b, err := os.ReadFile(path); err == nil && string(b) == owner {
					_ = os.Remove(path)
				}
			}, true
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, false
		}
		info, serr := os.Stat(path)
		if serr != nil || time.Since(info.ModTime()) < staleLock {
			return nil, false
		}
		_ = os.Remove(path)
	}
	return nil, false
}
