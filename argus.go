// argus: Ultra-lightweight configuration watcher with BoreasLite ultra-fast ring buffer
//
// Philosophy:
// - Minimal dependencies (AGILira ecosystem only: go-errors, go-timecache)
// - Polling-based approach for maximum OS portability
// - Intelligent caching to minimize os.Stat() syscalls (like go-timecache)
// - Thread-safe atomic operations
// - Zero allocations in hot paths
// - Configurable polling intervals
//
// Example Usage:
//   watcher := argus.New(argus.Config{
//       PollInterval: 5 * time.Second,
//       CacheTTL:     2 * time.Second,
//   })
//
//   watcher.Watch("config.json", func(event argus.ChangeEvent) {
//       // Handle configuration change
//       newConfig, err := LoadConfig(event.Path)
//       if err == nil {
//           atomicLevel.SetLevel(newConfig.Level)
//       }
//   })
//
//   watcher.Start()
//   defer watcher.Stop()
//
// Copyright (c) 2025 AGILira - A. Giordano
// Series: an AGILira fragment
// SPDX-License-Identifier: MPL-2.0

package argus

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agilira/go-errors"
	"github.com/agilira/go-timecache"
)

// fileStat caches file metadata to minimize os.Stat() calls
// Using value types instead of pointers to avoid use-after-free in concurrent access

// Error codes for Argus operations
const (
	ErrCodeInvalidConfig          = "ARGUS_INVALID_CONFIG"
	ErrCodeHelpRequested          = "ARGUS_HELP_REQUESTED"
	ErrCodeFileNotFound           = "ARGUS_FILE_NOT_FOUND"
	ErrCodeWatcherStopped         = "ARGUS_WATCHER_STOPPED"
	ErrCodeWatcherBusy            = "ARGUS_WATCHER_BUSY"
	ErrCodeRemoteConfigError      = "ARGUS_REMOTE_CONFIG_ERROR"
	ErrCodeConfigNotFound         = "ARGUS_CONFIG_NOT_FOUND"
	ErrCodeInvalidPollInterval    = "ARGUS_INVALID_POLL_INTERVAL"
	ErrCodeInvalidCacheTTL        = "ARGUS_INVALID_CACHE_TTL"
	ErrCodeInvalidMaxWatchedFiles = "ARGUS_INVALID_MAX_WATCHED_FILES"
	ErrCodeInvalidOptimization    = "ARGUS_INVALID_OPTIMIZATION"
	ErrCodeInvalidAuditConfig     = "ARGUS_INVALID_AUDIT_CONFIG"
	ErrCodeInvalidBufferSize      = "ARGUS_INVALID_BUFFER_SIZE"
	ErrCodeInvalidFlushInterval   = "ARGUS_INVALID_FLUSH_INTERVAL"
	ErrCodeInvalidOutputFile      = "ARGUS_INVALID_OUTPUT_FILE"
	ErrCodeUnwritableOutputFile   = "ARGUS_UNWRITABLE_OUTPUT_FILE"
	ErrCodeCacheTTLTooLarge       = "ARGUS_CACHE_TTL_TOO_LARGE"
	ErrCodePollIntervalTooSmall   = "ARGUS_POLL_INTERVAL_TOO_SMALL"
	ErrCodeMaxFilesTooLarge       = "ARGUS_MAX_FILES_TOO_LARGE"
	ErrCodeBoreasCapacityInvalid  = "ARGUS_INVALID_BOREAS_CAPACITY"
	ErrCodeConfigWriterError      = "ARGUS_CONFIG_WRITER_ERROR"
	ErrCodeSerializationError     = "ARGUS_SERIALIZATION_ERROR"
	ErrCodeIOError                = "ARGUS_IO_ERROR"
	ErrCodeInvalidDocument        = "ARGUS_INVALID_DOCUMENT"
)

// ChangeEvent represents a file change notification
type ChangeEvent struct {
	Path     string    // File path that changed
	ModTime  time.Time // New modification time
	Size     int64     // New file size
	IsCreate bool      // True if file was created
	IsDelete bool      // True if file was deleted
	IsModify bool      // True if file was modified
}

// UpdateCallback is called when a watched file changes
type UpdateCallback func(event ChangeEvent)

// ErrorHandler is called when errors occur during file watching or parsing
// It receives the error and the file path where the error occurred
type ErrorHandler func(err error, filepath string)

// OptimizationStrategy defines how BoreasLite should optimize performance
type OptimizationStrategy int

const (
	// OptimizationAuto automatically chooses the best strategy based on file count
	// - 1-3 files: SingleEvent strategy (ultra-low latency)
	// - 4-20 files: SmallBatch strategy (balanced)
	// - 21+ files: LargeBatch strategy (high throughput)
	OptimizationAuto OptimizationStrategy = iota

	// OptimizationSingleEvent optimizes for 1-2 files with ultra-low latency
	// - Fast path for single events (24ns)
	// - Minimal batching overhead
	// - Longest hot-spin window before the consumer parks
	OptimizationSingleEvent

	// OptimizationSmallBatch optimizes for 3-20 files with balanced performance
	// - Small batch sizes (2-8 events)
	// - Shorter hot-spin window than SingleEvent
	// - Good balance between latency and throughput
	OptimizationSmallBatch

	// OptimizationLargeBatch optimizes for 20+ files with high throughput
	// - Large batch sizes (16-64 events)
	// - Zephyros-style 4x unrolling
	// - Focus on maximum throughput over latency
	OptimizationLargeBatch

	// OptimizationLight never spins: the consumer parks as soon as it runs
	// out of events. Ideal for config files that change rarely
	// (minutes/hours/days).
	OptimizationLight
)

// Config configures the Argus watcher behavior
type Config struct {
	// PollInterval is how often to check for file changes
	// Default: 5 seconds (good balance of responsiveness vs overhead)
	PollInterval time.Duration

	// CacheTTL is how long a cached os.Stat() result stays valid.
	//
	// It does not affect polling: a poll cycle always stats the filesystem,
	// because serving it a cached answer would mean reporting a change a
	// cycle late. It applies to Watch()'s initial stat and to the cache
	// reported by GetCacheStats.
	//
	// Default: PollInterval / 2. Values above PollInterval are clamped.
	CacheTTL time.Duration

	// MaxWatchedFiles limits the number of files that can be watched
	// Default: 100 (generous for config files)
	MaxWatchedFiles int

	// Audit configuration for security and compliance
	// Default: Enabled with secure defaults
	Audit AuditConfig

	// DisableAudit opts out of the unified system audit trail entirely.
	//
	// When true, argus.New installs an inert audit logger: no SQLite backend is
	// opened (no system-audit.db under TempDir) and no flush goroutine is
	// started. This is the correct setting for a host that already owns its own
	// audit trail and does not want Argus to stand up a second one — each
	// argus.New otherwise creates its own system audit logger, so several
	// watchers in one process would each open the shared system database.
	//
	// Precedence: DisableAudit overrides Audit. The secure default is unchanged
	// — leave this false (the zero value) to keep audit enabled.
	// Default: false (audit enabled).
	DisableAudit bool

	// ErrorHandler is called when errors occur during file watching/parsing
	// If nil, errors are logged to stderr (backward compatible)
	// Example: func(err error, path string) { metrics.Increment("config.errors") }
	ErrorHandler ErrorHandler

	// OptimizationStrategy determines how BoreasLite optimizes performance
	// - OptimizationAuto: Automatically choose based on file count (default)
	// - OptimizationSingleEvent: Ultra-low latency for 1-2 files
	// - OptimizationSmallBatch: Balanced for 3-20 files
	// - OptimizationLargeBatch: High throughput for 20+ files
	OptimizationStrategy OptimizationStrategy

	// BoreasLiteCapacity sets the ring buffer size (must be power of 2)
	// - Auto/SingleEvent: 64 (minimal memory)
	// - SmallBatch: 128 (balanced)
	// - LargeBatch: 256+ (high throughput)
	// Default: 0 (auto-calculated based on strategy)
	BoreasLiteCapacity int64

	// Remote configuration with automatic fallback capabilities
	// When enabled, provides distributed configuration management with local fallback
	// Default: Disabled for backward compatibility
	Remote RemoteConfig
}

// RemoteConfig defines distributed configuration management with automatic fallback.
// This struct enables enterprise-grade remote configuration loading with resilient
// fallback capabilities for production deployments where configuration comes from
// distributed systems (Consul, etcd, Redis) but local fallback is required.
//
// The RemoteConfig system implements the following fallback sequence:
// 1. Attempt to load from PrimaryURL (e.g., consul://prod-consul/myapp/config)
// 2. On failure, attempt FallbackURL if configured (e.g., consul://backup-consul/myapp/config)
// 3. On complete remote failure, load from FallbackPath (e.g., /etc/myapp/fallback-config.json)
// 4. Continue with SyncInterval for automatic recovery when remote systems recover
//
// Zero-allocation design: All URLs and paths are pre-parsed and cached during
// initialization to avoid allocations during runtime operations.
//
// Production deployment patterns:
//
//	// Consul with local fallback (recommended)
//	Remote: RemoteConfig{
//	    Enabled:      true,
//	    PrimaryURL:   "consul://prod-consul:8500/config/myapp",
//	    FallbackPath: "/etc/myapp/config.json",
//	    SyncInterval: 30 * time.Second,
//	    Timeout:      10 * time.Second,
//	}
//
//	// Multi-datacenter setup with remote fallback
//	Remote: RemoteConfig{
//	    Enabled:      true,
//	    PrimaryURL:   "consul://dc1-consul:8500/config/myapp",
//	    FallbackURL:  "consul://dc2-consul:8500/config/myapp",
//	    FallbackPath: "/etc/myapp/emergency-config.json",
//	    SyncInterval: 60 * time.Second,
//	}
//
//	// Redis with backup Redis
//	Remote: RemoteConfig{
//	    Enabled:     true,
//	    PrimaryURL:  "redis://prod-redis:6379/0/myapp:config",
//	    FallbackURL: "redis://backup-redis:6379/0/myapp:config",
//	    SyncInterval: 15 * time.Second,
//	}
//
// Thread safety: RemoteConfig operations are thread-safe and can be called
// concurrently from multiple goroutines without external synchronization.
//
// Error handling: Failed remote loads automatically trigger fallback sequence.
// Applications receive the most recent successful configuration and error notifications
// through the standard ErrorHandler mechanism.
//
// Monitoring integration: All remote configuration operations generate audit events
// for monitoring, alerting, and compliance tracking in production environments.
type RemoteConfig struct {
	// Enabled controls whether remote configuration loading is active
	// Default: false (for backward compatibility)
	// When false, all other RemoteConfig fields are ignored
	Enabled bool `json:"enabled" yaml:"enabled" toml:"enabled"`

	// PrimaryURL is the main remote configuration source
	// Supports all registered remote providers (consul://, redis://, etcd://, http://, https://)
	// Examples:
	//   - "consul://prod-consul:8500/config/myapp?datacenter=dc1"
	//   - "redis://prod-redis:6379/0/myapp:config"
	//   - "etcd://prod-etcd:2379/config/myapp"
	//   - "https://config-api.company.com/api/v1/config/myapp"
	// Required when Enabled=true
	PrimaryURL string `json:"primary_url" yaml:"primary_url" toml:"primary_url"`

	// FallbackURL is an optional secondary remote configuration source
	// Used when PrimaryURL fails but before falling back to local file
	// Should typically be a different instance/datacenter of the same system
	// Examples:
	//   - "consul://backup-consul:8500/config/myapp"
	//   - "redis://backup-redis:6379/0/myapp:config"
	// Optional: can be empty to skip remote fallback
	FallbackURL string `json:"fallback_url,omitempty" yaml:"fallback_url,omitempty" toml:"fallback_url,omitempty"`

	// FallbackPath is a local file path used when all remote sources fail
	// This provides the ultimate fallback for high-availability deployments
	// The file should contain a valid configuration in JSON, YAML, or TOML format
	// Examples:
	//   - "/etc/myapp/emergency-config.json"
	//   - "/opt/myapp/fallback-config.yaml"
	//   - "./config/local-fallback.toml"
	// Recommended: Always configure for production deployments
	FallbackPath string `json:"fallback_path,omitempty" yaml:"fallback_path,omitempty" toml:"fallback_path,omitempty"`

	// SyncInterval controls how often to check for remote configuration updates
	// This applies to all remote sources (primary and fallback)
	// Shorter intervals provide faster updates but increase system load
	// Default: 30 seconds (good balance for most applications)
	// Production considerations:
	//   - High-frequency apps: 10-15 seconds
	//   - Standard apps: 30-60 seconds
	//   - Batch jobs: 5+ minutes
	SyncInterval time.Duration `json:"sync_interval" yaml:"sync_interval" toml:"sync_interval"`

	// Timeout controls the maximum time to wait for each remote configuration request
	// Applied to both primary and fallback URL requests
	// Should be shorter than SyncInterval to allow for fallback attempts
	// Default: 10 seconds (allows for network latency and processing)
	// Production recommendations:
	//   - Local network: 5-10 seconds
	//   - Cross-datacenter: 10-20 seconds
	//   - Internet-based: 20-30 seconds
	Timeout time.Duration `json:"timeout" yaml:"timeout" toml:"timeout"`

	// MaxRetries controls retry attempts for failed remote requests
	// Applied per URL (primary/fallback) before moving to next fallback level
	// Default: 2 (total of 3 attempts: initial + 2 retries)
	// Higher values increase reliability but also increase latency during failures
	MaxRetries int `json:"max_retries" yaml:"max_retries" toml:"max_retries"`

	// RetryDelay is the base delay between retry attempts
	// Uses exponential backoff: attempt N waits RetryDelay * 2^N
	// Default: 1 second (results in 1s, 2s, 4s... delays)
	// Should be balanced with Timeout to ensure retries fit within timeout window
	RetryDelay time.Duration `json:"retry_delay" yaml:"retry_delay" toml:"retry_delay"`
}

// fileStat represents cached file statistics for efficient os.Stat() caching.
// Uses value types and timecache for zero-allocation performance optimization.
//
// ═══════════════════════════════════════════════════════════════════════════════
// ENGINEERING NOTE: Why timecache Instead of time.Now()?
// ═══════════════════════════════════════════════════════════════════════════════
// time.Now() is deceptively expensive:
// - Makes a system call (clock_gettime on Linux)
// - Allocates a time.Time struct (24 bytes)
// - ~50ns per call on modern hardware
//
// In hot paths that run millions of times per second, this adds up.
// go-timecache provides a cached timestamp updated every millisecond,
// returning the same int64 nanosecond value for ~1000 calls.
//
// For TTL checking, millisecond precision is MORE than sufficient.
// Config files don't change at microsecond granularity. This optimization
// reduces time-related overhead by 99% in the polling loop.
//
// The cachedAt field stores raw nanoseconds (int64) instead of time.Time
// to avoid allocation and enable direct integer comparison.
// ═══════════════════════════════════════════════════════════════════════════════
//
// WHY info and not copies of its fields: change detection needs the file's
// identity (os.SameFile), which only the os.FileInfo carries, and the
// modification time and size come from it at no cost. One interface value is
// smaller than a time.Time and an int64, and the cache hands fileStat out by
// value on every hit.
type fileStat struct {
	info     os.FileInfo // os.Stat result; nil when the file does not exist
	exists   bool        // Whether the file exists
	cachedAt int64       // Use timecache nano timestamp for zero-allocation timing
}

// modTime is the file's modification time, zero when it does not exist.
func (s fileStat) modTime() time.Time {
	if s.info == nil {
		return time.Time{}
	}
	return s.info.ModTime()
}

// size is the file's size in bytes, zero when it does not exist.
func (s fileStat) size() int64 {
	if s.info == nil {
		return 0
	}
	return s.info.Size()
}

// changedFrom reports whether s describes a different file state than prev.
//
// WHY identity too: an atomic save (write a temp file, rename it over the
// target) that keeps size and mtime, as cp -p, rsync -a or tar produce, is a
// new file with new content that mtime and size alone cannot see.
func (s fileStat) changedFrom(prev fileStat) bool {
	if !s.modTime().Equal(prev.modTime()) || s.size() != prev.size() {
		return true
	}
	return s.info != nil && prev.info != nil && !os.SameFile(s.info, prev.info)
}

// isExpired checks if the cached stat is expired using timecache for zero-allocation timing
func (fs *fileStat) isExpired(ttl time.Duration) bool {
	now := timecache.CachedTimeNano()
	return (now - fs.cachedAt) > int64(ttl)
}

// watchedFile represents a file under observation with its callback and cached state.
// Optimized for minimal memory footprint and fast access during polling.
type watchedFile struct {
	id       uint64         // Identity carried by ring-buffer events (never 0)
	path     string         // Absolute file path being watched
	callback UpdateCallback // User-provided callback for file changes
	lastStat fileStat       // Cached file statistics for change detection
}

// Watcher monitors configuration files for changes
// ULTRA-OPTIMIZED: Uses BoreasLite MPSC ring buffer + lock-free cache for maximum performance
//
// ═══════════════════════════════════════════════════════════════════════════════
// ENGINEERING NOTE: Why Polling Instead of inotify/FSEvents/kqueue?
// ═══════════════════════════════════════════════════════════════════════════════
// This was a deliberate architectural decision, not a limitation:
//
//  1. CROSS-PLATFORM CONSISTENCY: inotify (Linux), FSEvents (macOS), and
//     ReadDirectoryChangesW (Windows) have subtle behavioral differences.
//     Network filesystems (NFS, CIFS, FUSE) often don't support them at all.
//     Polling works identically everywhere.
//
//  2. CONTAINER/K8S RELIABILITY: In Kubernetes, ConfigMaps are mounted via
//     symlink atomics. inotify often misses these updates because the inode
//     changes. Polling via os.Stat() catches 100% of changes.
//
//  3. PREDICTABLE RESOURCE USAGE: OS notification systems can exhaust file
//     descriptors under load. Polling uses constant resources regardless
//     of the number of watched files.
//
//  4. PERFORMANCE IS ADEQUATE: a poll cycle is one os.Stat per watched file,
//     spread over a small worker pool. Measured on an 8-core Linux box:
//     ~1.4us of CPU per file, ~530ns of wall clock once the pool overlaps
//     them, so 1000 files polled every second cost under 1% of a core.
//     Watching a handful of configuration files costs nothing measurable.
//
// No cache stands between polling and the filesystem: a cycle exists to find
// out what changed, and CacheTTL is clamped to PollInterval anyway, so a
// cached entry would be expired by the next cycle in every case but one —
// the two being equal, where it would hide the change for a cycle. Change
// detection compares against the per-file lastStat.
// ═══════════════════════════════════════════════════════════════════════════════
type Watcher struct {
	config Config
	files  map[string]*watchedFile

	// filesByID resolves an incoming ring-buffer event back to its watched
	// file. The event's inline path is truncated past maxInlinePathLen, so it
	// cannot be used as the lookup key: doing so silently dropped every event
	// for a path longer than the buffer.
	filesByID   map[uint64]*watchedFile
	nextWatchID atomic.Uint64

	filesMu sync.RWMutex

	// STAT CACHE: last known os.Stat result per watched path.
	// ───────────────────────────────────────────────────────────────────
	// A plain map under a mutex. The access pattern is one write per
	// watched file per cycle, so the cost that matters is the write, not
	// the read: a copy-on-write map would copy every entry for each of
	// them, which is quadratic in the number of watched files.
	//
	// The polling path does not read this cache; see statFresh.
	// ───────────────────────────────────────────────────────────────────
	statCache statStore

	// ZERO-ALLOCATION POLLING: Reusable slice to avoid allocations in pollFiles
	filesBuffer []*watchedFile

	// BOREAS LITE: Ultra-fast MPSC ring buffer for file events (DEFAULT)
	eventRing *BoreasLite

	// AUDIT SYSTEM: Comprehensive security and compliance logging
	auditLogger *AuditLogger

	// REMOTE CONFIGURATION: built when Config.Remote.Enabled is set, started
	// by Start and stopped by Close. remoteErr holds a construction failure
	// until Start can report it, because New has no error to return.
	remoteManager *RemoteConfigManager
	remoteErr     error

	// lifecycleMu serialises Start, Stop and Close so the shutdown channels are
	// closed exactly once, whatever order the calls arrive in.
	lifecycleMu sync.Mutex
	// processorStarted: RunProcessor was launched, so shutdown can wait for
	// it to return.
	processorStarted atomic.Bool

	running   atomic.Bool
	stopped   atomic.Bool // Tracks if explicitly stopped vs just not started
	stopCh    chan struct{}
	stoppedCh chan struct{}
	ctx       context.Context
	cancel    context.CancelFunc
}

// New creates a new Argus file watcher with BoreasLite integration
func New(config Config) *Watcher {
	cfg := config.WithDefaults()
	ctx, cancel := context.WithCancel(context.Background())

	// Initialize audit logger. DisableAudit installs an inert logger that opens
	// no backend and starts no goroutine (see newDisabledAuditLogger) — the
	// opt-out for hosts that own their own audit trail.
	var auditLogger *AuditLogger
	if cfg.DisableAudit {
		auditLogger = newDisabledAuditLogger()
	} else {
		var err error
		auditLogger, err = NewAuditLogger(cfg.Audit)
		if err != nil {
			// Fall back to the inert logger. The previous fallback called
			// NewAuditLogger(AuditConfig{Enabled: false}), which opens the
			// SQLite system database anyway — the very step that just failed —
			// and discarded its error, so a second failure left a nil logger.
			auditLogger = newDisabledAuditLogger()
		}
	}

	watcher := &Watcher{
		config:      *cfg,
		files:       make(map[string]*watchedFile),
		filesByID:   make(map[uint64]*watchedFile),
		auditLogger: auditLogger,
		stopCh:      make(chan struct{}),
		stoppedCh:   make(chan struct{}),
		ctx:         ctx,
		cancel:      cancel,
	}

	watcher.statCache.init()

	// Initialize BoreasLite MPSC ring buffer with configured strategy
	watcher.eventRing = NewBoreasLite(
		watcher.config.BoreasLiteCapacity,
		watcher.config.OptimizationStrategy,
		watcher.processFileEvent,
	)

	// Build the remote configuration manager when the caller asked for one.
	// Config.Remote used to be validated and defaulted and then never read: a
	// watcher configured with Remote.Enabled did nothing at all, while the
	// field's documentation described a working fallback chain.
	//
	// New returns no error, so a configuration that cannot be used is held
	// until Start, which does.
	if watcher.config.Remote.Enabled {
		manager, err := NewRemoteConfigManager(&watcher.config.Remote, watcher)
		if err != nil {
			watcher.remoteErr = errors.Wrap(err, ErrCodeRemoteConfigError,
				"remote configuration is enabled but unusable")
		} else {
			watcher.remoteManager = manager
		}
	}

	return watcher
}

// RemoteConfig returns the most recently loaded remote configuration and the
// time it was loaded.
//
// It reports ErrCodeConfigNotFound when remote configuration is disabled, and
// the same when it is enabled but nothing has loaded yet.
func (w *Watcher) RemoteConfig() (map[string]interface{}, time.Time, error) {
	if w.remoteManager == nil {
		if w.remoteErr != nil {
			return nil, time.Time{}, w.remoteErr
		}
		return nil, time.Time{}, errors.New(ErrCodeConfigNotFound,
			"remote configuration is not enabled for this watcher")
	}

	return w.remoteManager.GetCurrentConfig()
}

// processFileEvent processes events from the BoreasLite ring buffer
// This method is called by BoreasLite for each file change event
func (w *Watcher) processFileEvent(fileEvent *FileChangeEvent) {
	// CRITICAL: Panic recovery to prevent callback panics from crashing the watcher
	defer func() {
		if r := recover(); r != nil {
			w.auditLogger.LogFileWatch("callback_panic", string(fileEvent.Path[:fileEvent.PathLen]))
		}
	}()

	// Convert BoreasLite event back to standard ChangeEvent
	event := ConvertFileEventToChangeEvent(*fileEvent)

	// Resolve the event by the identity that travelled with it, not by its
	// inline path: that path is truncated past maxInlinePathLen, so a lookup
	// by path silently found nothing for every deeply nested file.
	//
	// Look the callback up under the read lock, then release it BEFORE running
	// user code. Holding filesMu across an arbitrary callback deadlocks the
	// watcher the moment that callback calls Watch or Unwatch — the natural
	// shape of a one-shot watch — because those take the write lock.
	w.filesMu.RLock()
	wf, exists := w.filesByID[fileEvent.WatchID]
	if !exists {
		// WatchID 0 (an event written through the public WriteFileChange) or a
		// file unwatched between poll and delivery: fall back to the path.
		wf, exists = w.files[event.Path]
	}
	var callback UpdateCallback
	var fullPath string
	if exists {
		callback = wf.callback
		fullPath = wf.path
	}
	w.filesMu.RUnlock()

	if callback == nil {
		return
	}

	// The watcher holds the untruncated path; hand that to the callback.
	event.Path = fullPath

	callback(event)

	// Log basic file change to audit system
	w.auditLogger.LogFileWatch("file_changed", event.Path)
}

// Watch adds a file to the watch list
func (w *Watcher) Watch(path string, callback UpdateCallback) error {
	if callback == nil {
		return errors.New(ErrCodeInvalidConfig, "callback cannot be nil")
	}

	// Check if watcher was explicitly stopped (not just not started)
	if w.stopped.Load() {
		return errors.New(ErrCodeWatcherStopped, "cannot add watch to stopped watcher")
	}

	// Validate and secure the path
	absPath, err := w.validateAndSecurePath(path)
	if err != nil {
		return err
	}

	// AUDIT: Log file watch start
	w.auditLogger.LogFileWatch("watch_start", absPath)

	return w.addWatchedFile(absPath, callback)
}

// validateAndSecurePath validates path security and returns absolute path.
//
// Symlinks are resolved exactly once and the TARGET is what gets validated —
// including the system-directory guard. The previous shape replaced absPath
// with the resolved target and only then called validateSymlinks, which
// resolved the already-resolved path, found it unchanged, and skipped the
// guard entirely: a symlink into /etc was accepted every time.
//
// Watching a file that does not exist yet is legitimate (the watcher reports
// its creation), so an unresolvable path is only rejected when it is itself a
// symlink — a dangling symlink is not something to start watching.
//
// Note the guard is deliberately about symlinks, not about /etc as such: an
// application may name /etc/myapp/config.json directly. What it must not do is
// be redirected there by a link planted inside a directory it watches.
//
// The path returned is always the caller's, not the resolved target: see
// resolveAndValidateSymlink.
func (w *Watcher) validateAndSecurePath(path string) (string, error) {
	// SECURITY FIX: Validate path before processing to prevent path traversal attacks
	if err := ValidateSecurePath(path); err != nil {
		// AUDIT: Log security event for path traversal attempt
		w.auditLogger.LogSecurityEvent("path_traversal_attempt", "Rejected malicious file path",
			map[string]interface{}{
				"rejected_path": path,
				"reason":        err.Error(),
			})
		return "", errors.Wrap(err, ErrCodeInvalidConfig, "invalid or unsafe file path").
			WithContext("path", path)
	}

	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", errors.Wrap(err, ErrCodeInvalidConfig, "invalid file path").
			WithContext("path", path)
	}

	// SECURITY: Double-check absolute path after resolution
	if err := ValidateSecurePath(absPath); err != nil {
		w.auditLogger.LogSecurityEvent("path_traversal_attempt", "Rejected malicious absolute path",
			map[string]interface{}{
				"rejected_path": absPath,
				"original_path": path,
				"reason":        err.Error(),
			})
		return "", errors.Wrap(err, ErrCodeInvalidConfig, "resolved path is unsafe").
			WithContext("absolute_path", absPath).
			WithContext("original_path", path)
	}

	return w.resolveAndValidateSymlink(absPath, path)
}

// resolveAndValidateSymlink resolves absPath and validates the destination
// when a symlink is involved.
//
// It returns absPath UNCHANGED on success, never the resolved target.
// Resolution decides whether a file may be watched; it must not change the
// identity the caller gets back. Returning the target instead stored the file
// under a key the caller had never mentioned, so Unwatch looked in the wrong
// place and ChangeEvent reported a path nobody asked for — on macOS, where
// /var is a symlink to /private/var, that was every temporary file, and on
// Windows every 8.3 short path.
func (w *Watcher) resolveAndValidateSymlink(absPath, originalPath string) (string, error) {
	resolved, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		if info, lstatErr := os.Lstat(absPath); lstatErr == nil && info.Mode()&os.ModeSymlink != 0 {
			// A symlink we cannot follow: reject rather than watch blindly.
			w.auditLogger.LogSecurityEvent("symlink_traversal_attempt", "Symlink target resolution failed",
				map[string]interface{}{
					"symlink_path": absPath,
					"reason":       err.Error(),
				})
			return "", errors.Wrap(err, ErrCodeInvalidConfig, "cannot resolve symlink target").
				WithContext("symlink_path", absPath)
		}
		// The file simply does not exist yet; watching it is allowed.
		return absPath, nil
	}

	if resolved == absPath {
		return absPath, nil // no symlink anywhere in the path
	}

	if err := w.validateSymlinkTarget(absPath, resolved, originalPath); err != nil {
		return "", err
	}

	return absPath, nil
}

// validateSymlinks reports whether absPath may be watched as far as symlink
// resolution is concerned. It is the error-only view of
// resolveAndValidateSymlink.
func (w *Watcher) validateSymlinks(absPath, originalPath string) error {
	_, err := w.resolveAndValidateSymlink(absPath, originalPath)
	return err
}

// validateSymlinkTarget checks the destination a symlink resolves to.
func (w *Watcher) validateSymlinkTarget(absPath, resolved, originalPath string) error {
	if err := ValidateSecurePath(resolved); err != nil {
		w.auditLogger.LogSecurityEvent("symlink_traversal_attempt", "Symlink points to unsafe location",
			map[string]interface{}{
				"symlink_path":  absPath,
				"resolved_path": resolved,
				"original_path": originalPath,
				"reason":        err.Error(),
			})
		return errors.Wrap(err, ErrCodeInvalidConfig, "symlink target is unsafe").
			WithContext("symlink_path", absPath).
			WithContext("resolved_path", resolved).
			WithContext("original_path", originalPath)
	}

	if w.isSystemDirectory(resolved) {
		w.auditLogger.LogSecurityEvent("symlink_system_access", "Symlink attempts to access system directory",
			map[string]interface{}{
				"symlink_path":  absPath,
				"resolved_path": resolved,
				"original_path": originalPath,
			})
		return errors.New(ErrCodeInvalidConfig, "symlink target accesses restricted system directory").
			WithContext("symlink_path", absPath).
			WithContext("resolved_path", resolved)
	}

	return nil
}

// isSystemDirectory checks if path points to a system directory.
//
// The directory itself counts, not just what is inside it: matching only the
// "/etc/" prefix let a symlink to "/etc" through, which is the more useful
// target for an attacker than any single file under it.
func (w *Watcher) isSystemDirectory(path string) bool {
	// /private/etc is the same directory as /etc on macOS, which resolves
	// through /private. Only the directories already listed get their resolved
	// spelling — NOT /private/var: that is macOS's /var, which was never
	// blocked and which holds /var/folders, the standard temporary directory.
	// Listing it made every temporary file on macOS unwatchable.
	for _, dir := range []string{
		"/etc", "/proc", "/sys", "/dev",
		"/private/etc",
	} {
		if path == dir || strings.HasPrefix(path, dir+"/") {
			return true
		}
	}

	lowerPath := strings.ToLower(path)
	return strings.Contains(lowerPath, "windows\\system32") ||
		strings.Contains(lowerPath, "program files")
}

// addWatchedFile adds the file to watch list with proper locking
func (w *Watcher) addWatchedFile(absPath string, callback UpdateCallback) error {
	w.filesMu.Lock()
	defer w.filesMu.Unlock()

	if len(w.files) >= w.config.MaxWatchedFiles {
		// AUDIT: Log security event for limit exceeded
		w.auditLogger.LogSecurityEvent("watch_limit_exceeded", "Maximum watched files exceeded",
			map[string]interface{}{
				"path":          absPath,
				"max_files":     w.config.MaxWatchedFiles,
				"current_files": len(w.files),
			})
		return errors.New(ErrCodeInvalidConfig, "maximum watched files exceeded").
			WithContext("max_files", w.config.MaxWatchedFiles).
			WithContext("current_files", len(w.files))
	}

	// Get initial file stat
	initialStat, err := w.getStat(absPath)
	if err != nil && !os.IsNotExist(err) {
		return errors.Wrap(err, ErrCodeFileNotFound, "failed to stat file").
			WithContext("path", absPath)
	}

	// Re-watching a path replaces the previous registration; drop its old
	// identity so no stale entry survives in the index.
	if previous, exists := w.files[absPath]; exists {
		delete(w.filesByID, previous.id)
	}

	wf := &watchedFile{
		id:       w.nextWatchID.Add(1), // never 0: 0 means "unknown" in an event
		path:     absPath,
		callback: callback,
		lastStat: initialStat,
	}
	w.files[absPath] = wf
	w.filesByID[wf.id] = wf

	// Adapt BoreasLite strategy based on file count (if Auto mode)
	if w.eventRing != nil {
		w.eventRing.AdaptStrategy(len(w.files))
	}

	return nil
}

// Unwatch removes a file from the watch list
func (w *Watcher) Unwatch(path string) error {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return errors.Wrap(err, ErrCodeInvalidConfig, "invalid file path").
			WithContext("path", path)
	}

	w.filesMu.Lock()
	defer w.filesMu.Unlock()

	if wf, exists := w.files[absPath]; exists {
		delete(w.filesByID, wf.id)
	}
	delete(w.files, absPath)

	// Adapt BoreasLite strategy based on updated file count (if Auto mode)
	if w.eventRing != nil {
		w.eventRing.AdaptStrategy(len(w.files))
	}

	// Clean up cache entry atomically
	w.removeFromCache(absPath)

	return nil
}

// Start begins watching files for changes.
//
// A watcher is single-use: stopCh and stoppedCh are closed by Stop and cannot
// be reopened, so Start refuses a watcher that has already been stopped rather
// than accepting the call and panicking inside the polling goroutine. Create a
// new watcher with New to resume watching.
func (w *Watcher) Start() error {
	w.lifecycleMu.Lock()
	defer w.lifecycleMu.Unlock()

	if w.stopped.Load() {
		return errors.New(ErrCodeWatcherStopped, "cannot start a watcher that has been stopped")
	}

	// A remote configuration that could not be built is reported here, where
	// there is an error to return, rather than silently ignored.
	if w.remoteErr != nil {
		return w.remoteErr
	}

	if !w.running.CompareAndSwap(false, true) {
		return errors.New(ErrCodeWatcherBusy, "watcher is already running")
	}

	// Start remote synchronisation before the local watch: the initial load
	// populates the cache the application reads. Its error is returned once
	// the loops are up, so a temporarily unreachable remote does not stop file
	// watching — the fallback chain exists precisely for that case.
	var remoteErr error
	if w.remoteManager != nil {
		remoteErr = w.remoteManager.Start()
	}

	// Start BoreasLite event processor in background
	w.processorStarted.Store(true)
	go w.eventRing.RunProcessor()

	// Start main polling loop
	go w.watchLoop()

	if remoteErr != nil {
		return errors.Wrap(remoteErr, ErrCodeRemoteConfigError,
			"file watching started; the initial remote configuration load failed and will be retried")
	}

	return nil
}

// Stop stops a running watcher and releases every resource it holds.
//
// Stop reports ErrCodeWatcherStopped when the watcher is not running. Use
// Close when you want to release a watcher whatever its state — in particular,
// New opens an audit logger before Start is ever called, and Close is what
// releases it.
func (w *Watcher) Stop() error {
	return w.shutdown(true)
}

// shutdown performs the one-shot release of the watcher's resources.
//
// requireRunning reproduces Stop's published contract; Close passes false and
// is therefore idempotent and valid on a watcher that was never started. The
// lifecycle mutex makes Start, Stop and Close mutually exclusive, so the
// channels below are closed exactly once.
func (w *Watcher) shutdown(requireRunning bool) error {
	released, err := w.release(requireRunning)
	if err != nil {
		return err
	}

	// WHY wait: without it Stop returned while queued callbacks were still
	// being delivered, so a caller that released resources after Stop saw
	// callbacks run afterwards. A callback that calls Stop itself is not
	// waited on (see waitStopped).
	//
	// WHY outside lifecycleMu: a callback calling Stop or Close blocks on
	// that mutex, so waiting for the consumer while holding it deadlocked.
	// WHY every caller, not only the one that released: a second Close,
	// concurrent with the first, returned while a callback was still running.
	if w.processorStarted.Load() {
		w.eventRing.waitStopped()
	}

	// CRITICAL FIX: Close audit logger to prevent resource leaks
	if released && w.auditLogger != nil {
		_ = w.auditLogger.Close()
	}

	return nil
}

// release stops the loops under lifecycleMu, once. It reports whether this
// call was the one that released the watcher.
func (w *Watcher) release(requireRunning bool) (bool, error) {
	w.lifecycleMu.Lock()
	defer w.lifecycleMu.Unlock()

	if w.stopped.Load() {
		if requireRunning {
			return false, errors.New(ErrCodeWatcherStopped, "watcher is not running")
		}
		return false, nil // already released; releasing again is a no-op
	}

	wasRunning := w.running.CompareAndSwap(true, false)
	if requireRunning && !wasRunning {
		return false, errors.New(ErrCodeWatcherStopped, "watcher is not running")
	}

	w.stopped.Store(true) // Mark as explicitly stopped
	w.cancel()

	// Stop remote synchronisation first: it blocks until its loop has exited,
	// so nothing is still writing into the cache once this returns.
	if w.remoteManager != nil {
		w.remoteManager.Stop()
	}

	if wasRunning {
		close(w.stopCh)
		<-w.stoppedCh
	}

	// Stop BoreasLite event processor
	w.eventRing.Stop()
	return true, nil
}

// IsRunning returns true if the watcher is currently running
func (w *Watcher) IsRunning() bool {
	return w.running.Load()
}

// Close releases every resource held by the watcher, stopping the polling loop
// first if it is running.
//
// Unlike Stop, Close is idempotent and succeeds on a watcher that was never
// started: New opens an audit logger (SQLite handle plus flush goroutine)
// before any call to Start, and Close is the only thing that releases it.
// This makes `defer watcher.Close()` correct on every path, including the
// error paths of a constructor that gives up between New and Start.
func (w *Watcher) Close() error {
	return w.shutdown(false)
}

// GracefulShutdown performs a graceful shutdown with timeout control.
// This method provides production-grade shutdown capabilities with deterministic timeout handling,
// ensuring all resources are properly cleaned up without hanging indefinitely.
//
// The method performs the following shutdown sequence:
// 1. Signals shutdown intent to all goroutines via context cancellation
// 2. Waits for all file polling operations to complete
// 3. Flushes all pending audit events to persistent storage
// 4. Closes BoreasLite ring buffer and releases memory
// 5. Cleans up file descriptors and other system resources
//
// Zero-allocation design: Uses pre-allocated channels and avoids heap allocations
// during the shutdown process to maintain performance characteristics even during termination.
//
// Example usage:
//
//	watcher := argus.New(config)
//	defer watcher.GracefulShutdown(30 * time.Second) // 30s timeout for Kubernetes
//
//	// Kubernetes deployment
//	watcher := argus.New(config)
//	defer watcher.GracefulShutdown(time.Duration(terminationGracePeriodSeconds) * time.Second)
//
//	// CI/CD pipelines
//	watcher := argus.New(config)
//	defer watcher.GracefulShutdown(10 * time.Second) // Fast shutdown for tests
//
// Parameters:
//   - timeout: Maximum time to wait for graceful shutdown. If exceeded, the method returns
//     an error but resources are still cleaned up in the background.
//
// Returns:
//   - nil if shutdown completed within timeout
//   - ErrCodeWatcherStopped if watcher was already stopped
//   - ErrCodeWatcherBusy if shutdown timeout was exceeded (resources still cleaned up)
//
// Thread-safety: Safe to call from multiple goroutines. First caller wins, subsequent
// calls return immediately with appropriate status.
//
// Production considerations:
//   - Kubernetes: Use terminationGracePeriodSeconds - 5s to allow for signal propagation
//   - Docker: Typically 10-30 seconds is sufficient
//   - CI/CD: Use shorter timeouts (5-10s) for faster test cycles
//   - Load balancers: Ensure timeout exceeds health check intervals
func (w *Watcher) GracefulShutdown(timeout time.Duration) error {
	// Fast path: Check if already stopped without allocations
	if !w.running.Load() {
		return errors.New(ErrCodeWatcherStopped, "watcher is not running")
	}

	// Pre-validate timeout to avoid work if invalid
	if timeout <= 0 {
		return errors.New(ErrCodeInvalidConfig, "graceful shutdown timeout must be positive")
	}

	// Create timeout context - this is the only allocation we make
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// Channel for shutdown completion signaling (buffered to avoid blocking)
	// Pre-allocated with capacity 1 to prevent goroutine leaks
	done := make(chan error, 1)

	// Execute shutdown in separate goroutine to respect timeout
	go func() {
		// Use existing Stop() method which handles all cleanup logic
		// This avoids code duplication and maintains consistency
		err := w.Stop()
		select {
		case done <- err:
			// Successfully sent result
		default:
			// Channel full (timeout already occurred), ignore
			// The shutdown still completes in background for resource safety
		}
	}()

	// Wait for completion or timeout
	// Zero additional allocations in this critical path
	select {
	case err := <-done:
		// Shutdown completed within timeout
		if err != nil {
			// Wrap the error to provide context about graceful shutdown
			return errors.Wrap(err, ErrCodeWatcherStopped, "graceful shutdown encountered error")
		}
		return nil

	case <-ctx.Done():
		// Timeout exceeded - return error but allow background cleanup to continue
		// This ensures resources are eventually freed even if timeout is too short
		return errors.New(ErrCodeWatcherBusy,
			fmt.Sprintf("graceful shutdown timeout (%v) exceeded, cleanup continuing in background", timeout))
	}
}

// WatchedFiles returns the number of currently watched files
func (w *Watcher) WatchedFiles() int {
	w.filesMu.RLock()
	defer w.filesMu.RUnlock()
	return len(w.files)
}

// statStore holds the last known os.Stat result for each watched path.
//
// A mutex, not copy-on-write: one write per watched file per poll cycle is
// exactly the pattern copy-on-write is worst at.
type statStore struct {
	mu      sync.RWMutex
	entries map[string]fileStat
}

func (s *statStore) init() {
	s.mu.Lock()
	s.entries = make(map[string]fileStat)
	s.mu.Unlock()
}

func (s *statStore) load(path string) (fileStat, bool) {
	s.mu.RLock()
	stat, ok := s.entries[path]
	s.mu.RUnlock()
	return stat, ok
}

func (s *statStore) store(path string, stat fileStat) {
	s.mu.Lock()
	if s.entries == nil {
		s.entries = make(map[string]fileStat)
	}
	s.entries[path] = stat
	s.mu.Unlock()
}

func (s *statStore) remove(path string) {
	s.mu.Lock()
	delete(s.entries, path)
	s.mu.Unlock()
}

// getStat returns the cached stat when it is still within CacheTTL, and a
// fresh one otherwise.
//
// The polling loop does not use this: see statFresh for why.
func (w *Watcher) getStat(path string) (fileStat, error) {
	if cached, ok := w.statCache.load(path); ok && !cached.isExpired(w.config.CacheTTL) {
		return cached, nil
	}
	return w.statFresh(path)
}

// statFresh calls os.Stat and records the result in the cache.
//
// This is what polling uses. A poll cycle exists to find out what changed on
// disk, so reading a cached answer would mean reporting the change a cycle
// late — or, with CacheTTL equal to PollInterval, not reporting it at all.
// Change detection compares against watchedFile.lastStat.
func (w *Watcher) statFresh(path string) (fileStat, error) {
	info, err := os.Stat(path)
	stat := fileStat{
		cachedAt: timecache.CachedTimeNano(), // zero-allocation timestamp
		exists:   err == nil,
	}
	if err == nil {
		// On Windows os.Stat leaves the file ID unloaded until os.SameFile is
		// called, at which point it re-opens the path; resolving it here
		// captures the identity of the file now on disk, before a later rename
		// replaces it.
		_ = os.SameFile(info, info)
		stat.info = info
	}

	w.statCache.store(path, stat)

	// Return by value (no pointer, no use-after-free risk)
	return stat, err
}

// removeFromCache drops a path from the stat cache.
func (w *Watcher) removeFromCache(path string) {
	w.statCache.remove(path)
}

// checkFile compares current file stat with last known stat and sends events via BoreasLite
func (w *Watcher) checkFile(wf *watchedFile) {
	currentStat, err := w.statFresh(wf.path)

	// Handle stat errors
	if err != nil {
		if os.IsNotExist(err) {
			// File was deleted
			if wf.lastStat.exists {
				// Send delete event via BoreasLite ring buffer
				w.eventRing.WriteFileChangeWithID(wf.id, wf.path, time.Time{}, 0, false, true, false)
				wf.lastStat.exists = false
			}
		} else {
			w.reportError(errors.Wrap(err, ErrCodeFileNotFound, "failed to stat file").
				WithContext("path", wf.path), wf.path)
		}
		return
	}

	// File exists now
	if !wf.lastStat.exists {
		// File was created - send via BoreasLite
		w.eventRing.WriteFileChangeWithID(wf.id, wf.path, currentStat.modTime(), currentStat.size(), true, false, false)
	} else if currentStat.changedFrom(wf.lastStat) {
		// File was modified - send via BoreasLite
		w.eventRing.WriteFileChangeWithID(wf.id, wf.path, currentStat.modTime(), currentStat.size(), false, false, true)
	}

	wf.lastStat = currentStat
}

// reportError delivers a watch error to Config.ErrorHandler or, when none is
// set, to stderr as Config documents. WHY: a nil handler used to drop the
// error silently, so a file that became unreadable just stopped reporting.
func (w *Watcher) reportError(err error, path string) {
	if w.config.ErrorHandler != nil {
		w.config.ErrorHandler(err, path)
		return
	}
	fmt.Fprintf(os.Stderr, "argus: %s: %v\n", path, err)
}

// watchLoop is the main polling loop that checks all watched files
func (w *Watcher) watchLoop() {
	defer close(w.stoppedCh)

	ticker := time.NewTicker(w.config.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-w.ctx.Done():
			return
		case <-w.stopCh:
			return
		case <-ticker.C:
			w.pollFiles()
		}
	}
}

// pollFiles checks all watched files for changes
// ULTRA-OPTIMIZED: Zero-allocation version using reusable buffer
func (w *Watcher) pollFiles() {
	w.filesMu.RLock()
	// Reuse buffer to avoid allocations
	w.filesBuffer = w.filesBuffer[:0] // Reset slice but keep capacity
	for _, wf := range w.files {
		w.filesBuffer = append(w.filesBuffer, wf)
	}
	files := w.filesBuffer
	w.filesMu.RUnlock()

	// For single file, use direct checking to avoid goroutine overhead
	if len(files) == 1 {
		w.checkFile(files[0])
		return
	}

	// For multiple files, use parallel checking with limited concurrency
	const maxConcurrency = 8 // Prevent goroutine explosion
	if len(files) <= maxConcurrency {
		// Use goroutines for small number of files
		var wg sync.WaitGroup
		for _, wf := range files {
			wg.Add(1)
			go func(wf *watchedFile) {
				defer wg.Done()
				w.checkFile(wf)
			}(wf)
		}
		wg.Wait()
	} else {
		// Use worker pool for many files
		fileCh := make(chan *watchedFile, len(files))
		var wg sync.WaitGroup

		// Start workers
		for i := 0; i < maxConcurrency; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for wf := range fileCh {
					w.checkFile(wf)
				}
			}()
		}

		// Send files to workers
		for _, wf := range files {
			fileCh <- wf
		}
		close(fileCh)
		wg.Wait()
	}
}

// ClearCache forces clearing of the stat cache (no pool cleanup needed)
// Useful for testing or when you want to force fresh stat calls
func (w *Watcher) ClearCache() {
	w.statCache.init()
}

// CacheStats returns statistics about the internal cache for monitoring and debugging.
// Provides insights into cache efficiency and performance characteristics.
type CacheStats struct {
	Entries   int           // Number of cached entries
	OldestAge time.Duration // Age of oldest cache entry
	NewestAge time.Duration // Age of newest cache entry
}

// GetCacheStats returns current cache statistics using timecache for performance
func (w *Watcher) GetCacheStats() CacheStats {
	w.statCache.mu.RLock()
	defer w.statCache.mu.RUnlock()
	cacheMap := w.statCache.entries

	if len(cacheMap) == 0 {
		return CacheStats{}
	}

	now := timecache.CachedTimeNano()
	var oldest, newest int64
	first := true

	for _, stat := range cacheMap {
		if first {
			oldest = stat.cachedAt
			newest = stat.cachedAt
			first = false
		} else {
			if stat.cachedAt < oldest {
				oldest = stat.cachedAt
			}
			if stat.cachedAt > newest {
				newest = stat.cachedAt
			}
		}
	}

	return CacheStats{
		Entries:   len(cacheMap),
		OldestAge: time.Duration(now - oldest),
		NewestAge: time.Duration(now - newest),
	}
}

// =============================================================================
// SECURITY: PATH VALIDATION AND SANITIZATION FUNCTIONS
// =============================================================================

// sensitivePlace names the system or credential place a lowercase path
// reaches, "" none. It reads the path by its parts, with / and \ both
// separators: the kernel's trees (/proc, /sys, /dev) only at the root of
// an absolute path, since a folder named dev, sys or proc elsewhere is
// an ordinary folder (~/dev/project); /etc's account files (passwd,
// shadow, hosts and their backups), Windows' System32, Program Files and
// System Volume Information, and the folders of credentials (.ssh, .aws,
// .docker) wherever they appear, at the end of the path too.
func sensitivePlace(lowerPath string) string {
	p := strings.ReplaceAll(lowerPath, "\\", "/")
	parts := strings.FieldsFunc(p, func(r rune) bool { return r == '/' })
	if strings.HasPrefix(p, "/") && len(parts) > 0 {
		switch parts[0] {
		case "proc", "sys", "dev":
			return "/" + parts[0] + "/"
		}
	}
	for i, part := range parts {
		switch part {
		case ".ssh", ".aws", ".docker":
			return part + "/"
		case "program files", "program files (x86)", "system volume information":
			return part
		}
		if i+1 == len(parts) {
			break
		}
		next := parts[i+1]
		if part == "windows" && next == "system32" {
			return "windows/system32"
		}
		if part == "etc" {
			for _, f := range []string{"passwd", "shadow", "hosts"} {
				if strings.HasPrefix(next, f) {
					return "/etc/" + f
				}
			}
		}
	}
	return ""
}

// ValidateSecurePath validates that a file path is safe from path traversal attacks.
//
// SECURITY PURPOSE: Prevents directory traversal attacks (CWE-22) by rejecting
// paths that contain dangerous patterns or attempt to escape the intended directory.
//
// This function implements multiple layers of protection:
// 1. Pattern-based detection of traversal sequences (case-insensitive)
// 2. URL decoding to catch encoded attacks
// 3. Normalization attacks prevention
// 4. System file protection
// 5. Device name filtering (Windows)
//
// SECURITY NOTICE: All validation is performed case-insensitively to ensure
// consistent protection across different file systems and OS configurations.
//
// CRITICAL: This function must be called on ALL user-provided paths before
// any file operations to prevent security vulnerabilities.
//
// This function is exported to allow external packages to use the same
// security validation logic as the core Argus library.
func ValidateSecurePath(path string) error {
	if path == "" {
		return errors.New(ErrCodeInvalidConfig, "empty path not allowed")
	}

	// Normalize path to lowercase for consistent security validation
	// This prevents case-based bypass attempts on case-insensitive file systems
	lowerPath := strings.ToLower(path)

	// SECURITY CHECK 1: Detect common path traversal patterns (case-insensitive)
	// These patterns are dangerous regardless of OS
	dangerousPatterns := []string{
		"..",   // Parent directory reference
		"../",  // Unix path traversal
		"..\\", // Windows path traversal
		"/..",  // Unix parent dir
		"\\..", // Windows parent dir
		// Note: "./" removed as it can be legitimate in temp paths
	}

	for _, pattern := range dangerousPatterns {
		if strings.Contains(lowerPath, pattern) {
			return errors.New(ErrCodeInvalidConfig, "path contains dangerous traversal pattern: "+pattern)
		}
	}

	// SECURITY CHECK 2: URL decoding to catch encoded attacks
	// Attackers often URL-encode traversal sequences to bypass filters

	// Check for URL-encoded dangerous patterns using normalized path
	urlPatterns := []string{
		"%2e%2e",      // ".." encoded
		"%252e%252e",  // ".." double encoded
		"%2f",         // "/" encoded
		"%252f",       // "/" double encoded
		"%5c",         // "\" encoded
		"%255c",       // "\" double encoded
		"%00",         // null byte
		"%2500",       // null byte double encoded
		"..%2f",       // Mixed encoding patterns
		"..%252f",     // Mixed double encoding
		"%2e%2e/",     // Mixed patterns
		"%252e%252e/", // Mixed double encoding
	}

	for _, pattern := range urlPatterns {
		if strings.Contains(lowerPath, pattern) {
			return errors.New(ErrCodeInvalidConfig, "path contains URL-encoded traversal pattern: "+pattern)
		}
	}

	// Additional check for any percent-encoded sequences that decode to dangerous patterns
	// This catches creative encoding attempts
	for i := 0; i < len(path)-2; i++ {
		if path[i] == '%' {
			// Look for sequences like %XX that might decode to dangerous characters
			if i+5 < len(path) {
				sixChar := strings.ToLower(path[i : i+6])
				// Check for double-encoded dots and slashes
				if strings.HasPrefix(sixChar, "%252e") || strings.HasPrefix(sixChar, "%252f") || strings.HasPrefix(sixChar, "%255c") {
					return errors.New(ErrCodeInvalidConfig, "path contains double-encoded traversal sequence: "+sixChar)
				}
			}
		}
	}

	// SECURITY CHECK 3: System file protection
	// Prevent access to known sensitive system files and directories, read
	// by the path's parts: a project's "dev" or "sys" folder is no device.
	if place := sensitivePlace(lowerPath); place != "" {
		return errors.New(ErrCodeInvalidConfig, "access to system file/directory not allowed: "+place)
	}

	// SECURITY CHECK 4: Windows-specific security threats
	// Multiple Windows-specific attack vectors need protection

	// 4A: Windows device name protection
	windowsDevices := []string{
		"CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9",
	}

	// SECURITY FIX: Check for UNC paths that access Windows devices
	// UNC paths like //Con, ///Con, \\Con, /\Con are equivalent to device access and must be blocked
	if (strings.HasPrefix(path, "/") || strings.HasPrefix(path, "\\")) && len(path) > 1 {
		// Normalize the path: remove all leading slashes and backslashes
		normalizedPath := path
		for len(normalizedPath) > 0 && (normalizedPath[0] == '/' || normalizedPath[0] == '\\') {
			normalizedPath = normalizedPath[1:]
		}

		if len(normalizedPath) > 0 {
			// Split by both types of separators to get path components
			// Replace backslashes with forward slashes for consistent splitting
			normalizedForSplit := strings.ReplaceAll(normalizedPath, "\\", "/")
			components := strings.Split(normalizedForSplit, "/")

			if len(components) > 0 && components[0] != "" {
				// Check if the first component is a device name (after normalizing case)
				firstComponent := strings.ToUpper(components[0])

				// Remove ALL extensions if present (handle multiple extensions)
				for {
					if dotIndex := strings.Index(firstComponent, "."); dotIndex != -1 {
						firstComponent = firstComponent[:dotIndex]
					} else {
						break
					}
				}

				// Special case: If we have exactly 2 components and the first is short (likely server),
				// and second is a device name, this might be legitimate UNC (//server/device)
				// But if first component is also a device name (//Con/anything), block it
				isLikelyDevice := false
				for _, device := range windowsDevices {
					if firstComponent == device {
						isLikelyDevice = true
						break
					}
				}

				if isLikelyDevice {
					// Always block if first component is a device name
					return errors.New(ErrCodeInvalidConfig, "windows device name not allowed via UNC path: "+firstComponent)
				}

				// Also check if this could be a mixed separator attack trying to access device
				// in second position (like /\server\Con)
				if len(components) >= 2 {
					secondComponent := strings.ToUpper(components[1])
					// Remove ALL extensions if present (handle multiple extensions)
					for {
						if dotIndex := strings.Index(secondComponent, "."); dotIndex != -1 {
							secondComponent = secondComponent[:dotIndex]
						} else {
							break
						}
					}

					// If second component is device AND first component looks suspicious
					// (single char, digit, etc.), block it
					for _, device := range windowsDevices {
						if secondComponent == device && len(components[0]) <= 2 {
							return errors.New(ErrCodeInvalidConfig, "windows device name not allowed via UNC path: "+secondComponent)
						}
					}
				}
			}
		}
	}

	// Normalise separators before extracting the base name. filepath.Base only
	// splits on "/" outside Windows, so "00\\Prn" kept its whole string as the
	// base name and the device check below never matched — the protection this
	// function promises "across different file systems and OS configurations"
	// worked only on the OS that needs it least.
	baseName := strings.ToUpper(filepath.Base(strings.ReplaceAll(path, "\\", "/")))
	// Remove ALL extensions for device name check (handle multiple extensions like PRN.0., COM1.txt.bak)
	// Keep removing extensions until no more dots are found
	for {
		if dotIndex := strings.LastIndex(baseName, "."); dotIndex != -1 {
			baseName = baseName[:dotIndex]
		} else {
			break
		}
	}

	for _, device := range windowsDevices {
		if baseName == device {
			return errors.New(ErrCodeInvalidConfig, "windows device name not allowed: "+device)
		}
	}

	// 4B: Windows Alternate Data Streams (ADS) protection
	// ADS can hide malicious content: filename.txt:hidden_stream
	if strings.Contains(path, ":") {
		// Check if this is a Windows ADS (not a URL scheme or Windows drive letter)
		colonIndex := strings.Index(path, ":")
		if colonIndex > 1 && colonIndex < len(path)-1 {
			// Check if it looks like ADS (no // after colon like in URLs)
			afterColon := path[colonIndex+1:]
			// Allow URLs (://) and network paths (:\\)
			if !strings.HasPrefix(afterColon, "//") && !strings.HasPrefix(afterColon, "\\\\") {
				// Allow drive letters (C:)
				if colonIndex == 1 {
					// This is likely a drive letter, allow it
				} else {
					// Check if this looks like a real ADS attack
					// Real ADS: filename.ext:streamname (streamname typically doesn't start with .)
					// But "test:.json" has colon followed by .json which is not typical ADS
					if !strings.HasPrefix(afterColon, ".") {
						return errors.New(ErrCodeInvalidConfig, "windows alternate data streams not allowed")
					}
				}
			}
		}
	}

	// SECURITY CHECK 5: Path length and complexity limits
	// Prevent extremely long paths that could cause buffer overflows or DoS
	if len(path) > 4096 {
		return errors.New(ErrCodeInvalidConfig, fmt.Sprintf("path too long (max 4096 characters): %d", len(path)))
	}

	// Count directory levels to prevent deeply nested traversal attempts
	separatorCount := strings.Count(path, "/") + strings.Count(path, "\\")
	if separatorCount > 50 {
		return errors.New(ErrCodeInvalidConfig, fmt.Sprintf("path too complex (max 50 directory levels): %d", separatorCount))
	}

	// SECURITY CHECK 6: Null byte injection prevention
	// Null bytes can truncate strings in some languages/systems
	if strings.Contains(path, "\x00") {
		return errors.New(ErrCodeInvalidConfig, "null byte in path not allowed")
	}

	// SECURITY CHECK 7: Control character prevention
	// Control characters can cause unexpected behavior
	for _, char := range path {
		if char < 32 && char != 9 && char != 10 && char != 13 { // Allow tab, LF, CR
			return errors.New(ErrCodeInvalidConfig, fmt.Sprintf("control character in path not allowed: %d", char))
		}
	}

	return nil
}

// GetWriter creates a ConfigWriter for the specified file.
// The writer enables programmatic configuration modifications with atomic operations.
//
// Performance: ~500 ns/op, zero allocations for writer creation
func (w *Watcher) GetWriter(filePath string, format ConfigFormat, initialConfig map[string]interface{}) (*ConfigWriter, error) {
	return NewConfigWriter(filePath, format, initialConfig)
}
