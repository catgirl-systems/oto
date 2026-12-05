package daemon

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/catgirl-systems/oto/internal/config"
	"github.com/catgirl-systems/oto/internal/diagnostics"
	"github.com/catgirl-systems/oto/internal/portmap"
	"github.com/catgirl-systems/oto/internal/soulseek"
	"github.com/catgirl-systems/oto/internal/stats"
	"github.com/catgirl-systems/oto/internal/storage"
	"github.com/catgirl-systems/oto/internal/storage/db"
)

var (
	ErrClosed                = errors.New("daemon: closed")
	ErrNotStarted            = errors.New("daemon: not connected")
	ErrSearchNotFound        = errors.New("daemon: search not found")
	ErrListenPortUnavailable = errors.New("daemon: listening port unavailable")
	ErrScanBusy              = errors.New("daemon: share scan already in progress")
)

type Status string

const (
	StatusStopped      Status = "stopped"
	StatusConnecting   Status = "connecting"
	StatusConnected    Status = "connected"
	StatusReconnecting Status = "reconnecting"
	StatusError        Status = "error"
)

type Presence string

const (
	PresenceOffline Presence = "offline"
	PresenceAway    Presence = "away"
	PresenceOnline  Presence = "online"
)

const searchPageSize = 100

type ShareScan struct {
	Audio       soulseek.AudioScan `json:"audio"`
	ID          uint64             `json:"id"`
	State       string             `json:"state"`
	Root        string             `json:"root,omitempty"`
	Files       uint64             `json:"files"`
	Directories uint64             `json:"directories"`
	StartedAt   time.Time          `json:"started_at"`
	FinishedAt  time.Time          `json:"finished_at,omitempty"`
	ElapsedMS   int64              `json:"elapsed_ms"`
	Error       string             `json:"error,omitempty"`
}

type Snapshot struct {
	CommunityCapabilities []string             `json:"community_capabilities"`
	Logging               *diagnostics.Status  `json:"logging,omitempty"`
	Shutdown              *ShutdownStatus      `json:"shutdown,omitempty"`
	StatsWarning          string               `json:"stats_warning,omitempty"`
	Status                Status               `json:"status"`
	Presence              Presence             `json:"presence"`
	Error                 string               `json:"error,omitempty"`
	PublicIP              string               `json:"public_ip,omitempty"`
	PublicPort            uint16               `json:"public_port,omitempty"`
	Config                config.SafeConfig    `json:"config"`
	PendingAPIAuthCount   int                  `json:"pending_api_auth_count"`
	PendingAPIAuthName    string               `json:"pending_api_auth_name,omitempty"`
	Shares                []config.Share       `json:"shares"`
	ShareScan             *ShareScan           `json:"share_scan,omitempty"`
	ShareIndexRevision    uint64               `json:"share_index_revision"`
	DownloadNotification  DownloadNotification `json:"download_notification"`
	BuddyNotification     DownloadNotification `json:"buddy_notification"`
	ServerAnnouncement    ServerAnnouncement   `json:"server_announcement"`
	Downloads             []Download           `json:"downloads"`
	Transfers             []Transfer           `json:"transfers"`
}

type PasswordChangeResult struct {
	Changed bool   `json:"changed"`
	Saved   bool   `json:"saved"`
	Warning string `json:"warning,omitempty"`
}

type SearchResult struct {
	Username    string `json:"username"`
	Path        string `json:"path"`
	Extension   string `json:"extension,omitempty"`
	CountryCode string `json:"country_code,omitempty"`
	Size        uint64 `json:"size"`
	Directory   bool   `json:"directory"`
	SlotFree    bool   `json:"slot_free"`
	Speed       uint32 `json:"speed"`
	Queue       uint32 `json:"queue"`
	Bitrate     uint32 `json:"bitrate,omitempty"`
	Duration    uint32 `json:"duration,omitempty"`
	VBR         bool   `json:"vbr,omitempty"`
	VBRKnown    bool   `json:"vbr_known,omitempty"`
	SampleRate  uint32 `json:"sample_rate,omitempty"`
	BitDepth    uint32 `json:"bit_depth,omitempty"`
	Public      bool   `json:"public"`
}
type Search struct {
	SearchContext
	Usernames []string `json:"usernames,omitempty"`
	ID        string
	Query     string
	Results   []SearchResult
}
type SearchPage struct {
	SearchContext
	Usernames  []string       `json:"usernames,omitempty"`
	ID         string         `json:"id"`
	Query      string         `json:"query"`
	Results    []SearchResult `json:"results"`
	Cursor     int            `json:"cursor"`
	NextCursor int            `json:"next_cursor,omitempty"`
	Total      int            `json:"total"`
	FoundTotal int            `json:"found_total"`
	// Searching reports that results are still arriving; fetch again to see more.
	Searching bool `json:"searching,omitempty"`
}

type Transfer struct {
	ID                    string  `json:"id"`
	Username              string  `json:"username"`
	Filename              string  `json:"filename"`
	Direction             string  `json:"direction" enum:"download,upload"`
	State                 string  `json:"state" enum:"queued,incomplete,running,finalizing,retrying,paused,completed,cancelled,filtered,rejected,failed,interrupted"`
	Done                  uint64  `json:"done"`
	Total                 uint64  `json:"total"`
	ElapsedMS             *uint64 `json:"elapsed_ms"`
	SpeedBPS              uint64  `json:"speed_bps"`
	ETASeconds            *uint64 `json:"eta_seconds"`
	WaitingForPeerSeconds *uint64 `json:"waiting_for_peer_seconds,omitempty"`
	RetryInSeconds        *uint64 `json:"retry_in_seconds,omitempty"`
	Queue                 uint32  `json:"queue,omitempty"`
	Error                 string  `json:"error,omitempty"`
}

type Download struct {
	StatsAccount string    `json:"stats_account,omitempty"`
	FilterBypass bool      `json:"filter_bypass,omitempty"`
	ID           string    `json:"id"`
	Username     string    `json:"username"`
	Filename     string    `json:"filename"`
	Size         uint64    `json:"size"`
	Offset       uint64    `json:"offset"`
	DownloadDir  string    `json:"download_dir,omitempty"`
	Destination  string    `json:"destination"`
	State        string    `json:"state"` // queued, incomplete, running, finalizing, paused, retrying, completed, cancelled, failed
	RetryAt      time.Time `json:"retry_at,omitempty"`
	Error        string    `json:"error,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}
type Journal struct {
	UploadQueueSequence uint64     `json:"upload_queue_sequence,omitempty"`
	StatsSince          time.Time  `json:"stats_since,omitempty"`
	UploadSequence      uint64     `json:"upload_sequence"`
	Uploads             []Upload   `json:"uploads,omitempty"`
	DownloadSequence    uint64     `json:"download_sequence"`
	Downloads           []Download `json:"downloads"`
}

type DownloadItem struct {
	Filename    string `json:"filename"`
	Size        uint64 `json:"size"`
	Offset      uint64 `json:"offset,omitempty"`
	Destination string `json:"destination,omitempty"`
}
type DownloadRequest struct {
	Username    string         `json:"username"`
	DownloadDir string         `json:"download_dir,omitempty"`
	Files       []DownloadItem `json:"files"`
}

type FolderDownloadRequest struct {
	Username    string         `json:"username"`
	DownloadDir string         `json:"download_dir,omitempty"`
	Folder      string         `json:"folder"`
	Destination string         `json:"destination,omitempty"`
	Subfolders  []string       `json:"subfolders,omitempty"`
	Files       []DownloadItem `json:"files,omitempty"`
	Recursive   bool           `json:"recursive"`
}

type portMapping interface {
	Close() error
}

type portMappingOpener func(context.Context, uint16, bool, bool, func(uint16)) (portMapping, error)

// Service is the daemon. Its locks, in acquisition order:
//
//	lifecycleMu -> uploadMu -> mu -> searchMu
//	shareStorageMu -> mu
//	telemetry.flushMu -> mu
//
// mu guards nearly all state, including community and the upload maps.
// searchMu guards only searches, and apiAuth.mu only apiAuth; apiAuth.mu is
// never held with another lock. lifecycleMu, uploadMu and shareStorageMu own
// no fields: they serialize session changes, session cutoff against upload
// actions, and share snapshot storage.
//
// Method suffixes name the lock the caller must already hold: ...Lifecycle
// means lifecycleMu, and ...Locked means the lock guarding the state it
// touches (mu, or searchMu in search_store.go, or apiAuth.mu in
// api_auth.go). A ...Lifecycle method may take mu itself; a ...Locked method
// never takes the lock it requires.
type Service struct {
	diagnostics            *diagnostics.Manager
	telemetry              *telemetryState
	community              communityState
	mu                     sync.RWMutex
	lifecycleMu            sync.Mutex
	uploadMu               sync.Mutex
	uploadEpoch            uint64
	uploadRecoveryReady    chan struct{}
	uploadAccounts         map[uint64]string
	uploadOwners           map[string]uploadOwner
	uploadCancelEligible   map[string]uploadOwner
	uploadKeys             map[string]string
	cfg                    config.Config
	configPath             string
	runCtx                 context.Context
	runCancel              context.CancelFunc
	shares                 *soulseek.ShareIndex
	client                 *soulseek.Client
	mapping                portMapping
	portMapOpen            portMappingOpener
	portCheck              listeningPortChecker
	journal                Journal
	searchMu               sync.Mutex           // guards searches; taken after mu when both are held
	sharePersisted         *soulseek.ShareIndex // last share index written to the database
	downloadIndex          journalIndex         // ID -> position in journal.Downloads, validated on use
	uploadIndex            journalIndex         // ID -> position in journal.Uploads, validated on use
	searches               map[string]*storedSearch
	wishlist               []wishlistEntry
	wishlistNextID         uint64
	wishlistCursor         int
	wishlistServerInterval time.Duration
	wishlistWake           chan struct{}
	retryWake              chan struct{} // a download entered retrying
	wishlistSearch         func(context.Context, *soulseek.Client, string, bool) ([]soulseek.SearchResult, error)
	wishlistNotify         func(context.Context, string, int) error
	browses                map[string]loadedBrowse
	browseProgress         map[string]trackedBrowse
	fullBrowse             fullBrowseFunc
	fullBrowseDirectories  func(context.Context, *soulseek.Client, string, func(uint64, uint64)) ([]soulseek.ShareDirectory, error)
	profileFetch           func(context.Context, *soulseek.Client, string) (soulseek.PeerProfile, error)
	browseSeq              uint64
	browseProgressSeq      uint64
	transfers              map[string]Transfer
	transferTiming         map[string]transferTiming
	downloadSlots          chan struct{}
	downloadCancels        map[string]context.CancelFunc
	receivedOffers         map[string]*soulseek.DownloadOffer
	receivedAddresses      map[string]netip.Addr
	downloadDone           map[string]chan struct{}
	downloadPeers          map[string]chan struct{}
	ctx                    context.Context
	cancel                 context.CancelFunc
	shareWatchCancel       context.CancelFunc
	shareIndexBuilder      func(context.Context, []config.Share) (*soulseek.ShareIndex, error)
	downloadNotification   DownloadNotification
	buddyNotifyActive      bool
	serverAnnouncement     ServerAnnouncement
	desktopNotify          func(context.Context, string, string) error
	shareScanGate          chan struct{}
	scanCtx                context.Context
	scanCancel             context.CancelFunc
	activeScanCancel       context.CancelCauseFunc
	shareCancelEpoch       uint64
	shareCancelWake        chan struct{}
	shareScanID            uint64
	shareScan              *ShareScan
	shareIndexRevision     uint64
	shareRescanDelay       time.Duration
	shareWatchGeneration   uint64
	listenPortFile         string
	listenPortInterval     time.Duration
	listenPort             uint16
	reconnectWake          chan struct{}
	closed                 bool
	shuttingDown           bool
	shutdownClient         *soulseek.Client
	requeueDownloads       bool
	status                 Status
	presence               Presence
	lastErr                string
	seq                    uint64
	journalPath            string
	stateDB                *storage.DB
	completionRetries      map[string]completionRetry
	apiAuth                apiAuthState
	shareStorageMu         sync.Mutex
	wg                     sync.WaitGroup
	sessionWG              sync.WaitGroup
	downloadWG             sync.WaitGroup
}

func validateConfig(cfg config.Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	if err := ValidateSearchFilter(cfg.Search.DefaultFilter); err != nil {
		return fmt.Errorf("config: invalid search default filter: %w", err)
	}
	return nil
}

func New(cfg config.Config, path string) (*Service, error) {
	level, err := config.NormalizeLogLevel(cfg.Logging.Level)
	if err != nil {
		return nil, err
	}
	cfg.Logging.Level = level
	cfg.Bandwidth.Profiles = slices.Clone(cfg.Bandwidth.Profiles)
	cfg.Shares = slices.Clone(cfg.Shares)
	rules, err := config.NormalizeShareExclusions(cfg.ShareExclusions)
	if err != nil {
		return nil, err
	}
	cfg.ShareExclusions = rules
	cfg.Downloads.FilterPatterns, err = config.NormalizeDownloadFilters(cfg.Downloads.FilterPatterns)
	if err != nil {
		return nil, err
	}
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	index, err := soulseek.NewShareIndexWithExclusions(rules)
	if err != nil {
		return nil, err
	}
	scanCtx, scanCancel := context.WithCancel(context.Background())
	s := &Service{downloadNotification: DownloadNotification{SessionID: rand.Text()}, desktopNotify: notifyDesktop, scanCtx: scanCtx, scanCancel: scanCancel, cfg: cfg, configPath: config.ConfigPath(), shares: index, searches: make(map[string]*storedSearch), wishlistWake: make(chan struct{}, 1), retryWake: make(chan struct{}, 1), wishlistSearch: func(ctx context.Context, client *soulseek.Client, query string, automatic bool) ([]soulseek.SearchResult, error) {
		if automatic {
			return client.WishlistSearch(ctx, query)
		}
		return client.Search(ctx, query)
	}, wishlistNotify: notifyWishlist, browses: make(map[string]loadedBrowse), browseProgress: make(map[string]trackedBrowse), fullBrowse: func(ctx context.Context, client *soulseek.Client, username string, progress func(received, total uint64)) ([]soulseek.ShareEntry, error) {
		return client.BrowseUserWithProgress(ctx, username, "", progress)
	}, transfers: make(map[string]Transfer), uploadCancelEligible: make(map[string]uploadOwner), completionRetries: make(map[string]completionRetry), apiAuth: newAPIAuthState(), downloadSlots: make(chan struct{}, cfg.DownloadSlots), downloadCancels: make(map[string]context.CancelFunc), downloadDone: make(map[string]chan struct{}), downloadPeers: make(map[string]chan struct{}), shareScanGate: make(chan struct{}, 1), shareRescanDelay: DefaultShareRescanDelay, listenPortInterval: DefaultListenPortReconcileInterval, portCheck: defaultListeningPortCheck, reconnectWake: make(chan struct{}, 1), status: StatusStopped, presence: PresenceOffline, journalPath: path}
	s.portMapOpen = func(ctx context.Context, port uint16, natPMP, upnp bool, changed func(uint16)) (portMapping, error) {
		return portmap.OpenWithLogger(ctx, port, natPMP, upnp, changed, s.logger())
	}
	s.fullBrowseDirectories = func(ctx context.Context, client *soulseek.Client, username string, progress func(uint64, uint64)) ([]soulseek.ShareDirectory, error) {
		return client.BrowseUserDirectoriesWithProgress(ctx, username, progress)
	}
	s.stateDB, err = storage.OpenDaemon(path)
	if err != nil {
		scanCancel()
		return nil, err
	}
	fail := func(err error) (*Service, error) { scanCancel(); _ = s.stateDB.Close(); return nil, err }
	if err = s.loadState(); err != nil {
		return fail(fmt.Errorf("daemon: load state: %w", err))
	}
	if err = s.recoverCommunityOutbox(context.Background(), ""); err != nil {
		return fail(fmt.Errorf("daemon: recover private outbox: %w", err))
	}
	if err = s.loadCommunityLocked(context.Background()); err != nil {
		return fail(fmt.Errorf("daemon: load community: %w", err))
	}
	// Load durable records before recovering abandoned attempts.
	if err = s.loadWishlist(); err != nil {
		return fail(fmt.Errorf("daemon: load wishlist: %w", err))
	}
	if err = s.initShareStorage(); err != nil {
		return fail(fmt.Errorf("daemon: init share storage: %w", err))
	}
	s.initTelemetry()
	s.community.identity.Daemon = s.telemetry.session
	if err = s.ensureStatsSince(); err != nil {
		return fail(fmt.Errorf("daemon: save statistics start: %w", err))
	}
	if err = s.recoverActiveAttempts(); err != nil {
		return fail(fmt.Errorf("daemon: recover active attempts: %w", err))
	}
	s.restoreUploadJournal()
	return s, nil
}

func (s *Service) SetConfigPath(path string) {
	s.mu.Lock()
	if path != "" {
		s.configPath = path
	}
	s.mu.Unlock()
}
func (s *Service) Config() config.SafeConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.Redacted()
}

// Status returns the current daemon status without building a full snapshot.
func (s *Service) Status() Status {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.status
}

func (s *Service) Snapshot() Snapshot { return s.snapshot(true) }

// SnapshotSummary is Snapshot without the download journal and transfer list,
// for clients that poll often and fetch transfers separately.
func (s *Service) SnapshotSummary() Snapshot { return s.snapshot(false) }

func (s *Service) snapshot(withTransfers bool) Snapshot {
	logging := s.loggingStatus()
	now := time.Now()
	s.mu.RLock()
	client := s.client
	publicIP, publicPort := "", uint16(0)
	if s.status == StatusConnected && s.client != nil {
		publicIP, publicPort = s.client.PublicIP(), s.client.PublicPort()
	}
	var scan *ShareScan
	if s.shareScan != nil {
		x := *s.shareScan
		if x.State == "scanning" || x.State == "cancelling" || x.State == "publishing" {
			x.ElapsedMS = time.Since(x.StartedAt).Milliseconds()
		}
		scan = &x
	}
	warning := ""
	if s.telemetry != nil {
		warning = s.telemetry.warning
	}
	snapshot := Snapshot{Logging: logging, StatsWarning: warning, Status: s.status, Presence: s.presence, Error: s.lastErr, PublicIP: publicIP, PublicPort: publicPort, Config: s.cfg.Redacted(), Shares: append([]config.Share(nil), s.cfg.Shares...), ShareScan: scan, ShareIndexRevision: s.shareIndexRevision, DownloadNotification: s.downloadNotification}
	if withTransfers {
		snapshot.Downloads, snapshot.Transfers = append([]Download(nil), s.journal.Downloads...), s.transferValuesLocked(now)
	}
	snapshot.CommunityCapabilities = communityCapabilities()
	snapshot.BuddyNotification = s.community.buddyNotification
	snapshot.ServerAnnouncement = s.serverAnnouncement
	if s.shuttingDown {
		snapshot.Shutdown = &ShutdownStatus{}
		if s.shutdownClient != nil {
			snapshot.Shutdown.Draining, snapshot.Shutdown.ActiveUploads = s.shutdownClient.UploadDrainStatus()
		}
	}
	s.mu.RUnlock()
	snapshot.PendingAPIAuthCount, snapshot.PendingAPIAuthName = s.PendingAPIAuthSummary()
	addDownloadWaits(snapshot.Transfers, client, now)
	return snapshot
}

// Start initializes daemon-owned work and optionally starts a Soulseek session.
func (s *Service) Start(ctx context.Context) error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	s.mu.Lock()
	if s.closed || s.shuttingDown {
		s.mu.Unlock()
		return ErrClosed
	}
	if s.runCancel != nil {
		s.mu.Unlock()
		return nil
	}
	s.runCtx, s.runCancel = context.WithCancel(ctx)
	runCtx := s.runCtx
	shares := append([]config.Share(nil), s.cfg.Shares...)
	rules := slices.Clone(s.cfg.ShareExclusions)
	generation := s.shareWatchGeneration
	revision := s.shareIndexRevision
	connect := s.cfg.Soulseek.ConnectOnStartup
	s.mu.Unlock()

	if idx, err := s.loadShareIndexCache(shares, rules); err == nil {
		s.mu.Lock()
		// A manual scan may have published while the cache was loading.
		if !s.closed && runCtx.Err() == nil && s.shareIndexRevision == revision {
			s.shares = idx
			s.shareIndexRevision++
		}
		s.sharePersisted = idx // loaded from the database, so already stored
		s.mu.Unlock()
	} else {
		if !errors.Is(err, os.ErrNotExist) {
			s.event(slog.LevelWarn, "share_index_cache_load_failed", err)
		}
		if err := s.runShareScan(runCtx, shares, rules, generation, false, nil, func(index *soulseek.ShareIndex) error {
			return s.publishShareIndex(generation, index)
		}); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, ErrScanCancelled) {
			s.mu.Lock()
			s.lastErr = err.Error()
			s.mu.Unlock()
		}
	}

	s.mu.Lock()
	if s.closed || s.shuttingDown {
		s.mu.Unlock()
		return ErrClosed
	}
	s.restartShareWatcherLocked()
	s.startListenPortWatcherLocked()
	s.wg.Add(1)
	go s.wishlistLoop(s.runCtx)
	s.wg.Add(1)
	go s.telemetryLoop(s.runCtx)
	s.wg.Add(1)
	go s.awayLoop(s.runCtx)
	s.mu.Unlock()
	if connect {
		return s.setPresenceLifecycle(PresenceOnline)
	}
	return nil
}

func (s *Service) SetPresence(presence Presence) error {
	if presence != PresenceOffline && presence != PresenceAway && presence != PresenceOnline {
		return fmt.Errorf("daemon: invalid presence %q", presence)
	}
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.mu.RLock()
	closed := s.closed || s.shuttingDown
	s.mu.RUnlock()
	if closed {
		return ErrClosed
	}
	s.mu.Lock()
	s.community.away.automatic = false
	s.noteCommunityActivityLocked(time.Now())
	s.mu.Unlock()
	if presence == PresenceOffline {
		s.stopSessionLifecycle(true)
		return nil
	}
	return s.setPresenceLifecycle(presence)
}

func (s *Service) ChangePassword(ctx context.Context, password string) (PasswordChangeResult, error) {
	if strings.TrimSpace(password) == "" {
		return PasswordChangeResult{}, errors.New("daemon: password cannot be empty")
	}
	if _, overridden := os.LookupEnv("OTO_PASSWORD"); overridden {
		return PasswordChangeResult{}, errors.New("daemon: password is controlled by OTO_PASSWORD; update that environment source directly")
	}

	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.mu.RLock()
	if s.shuttingDown {
		s.mu.RUnlock()
		return PasswordChangeResult{}, ErrClosed
	}
	client := s.client
	s.mu.RUnlock()
	if client == nil {
		return PasswordChangeResult{}, ErrNotStarted
	}
	if err := client.ChangePassword(ctx, password); err != nil {
		return PasswordChangeResult{}, err
	}

	result := PasswordChangeResult{Changed: true}
	s.mu.Lock()
	s.cfg.Soulseek.Password = password
	err := s.cfg.Save(s.configPath)
	s.mu.Unlock()
	if err != nil {
		result.Warning = fmt.Sprintf("password changed on Soulseek but config was not saved: %v; fix the config path and press s to retry", err)
		return result, nil
	}
	result.Saved = true
	return result, nil
}

// setPresenceLifecycle requires lifecycleMu.
func (s *Service) setPresenceLifecycle(presence Presence) error {
	s.mu.Lock()
	if s.closed || s.shuttingDown {
		s.mu.Unlock()
		return ErrClosed
	}
	if s.runCtx == nil {
		s.mu.Unlock()
		return ErrNotStarted
	}
	if s.presence == presence && s.client != nil {
		s.mu.Unlock()
		return nil
	}
	if presence != s.presence || presence != PresenceAway {
		s.community.away.replies = nil
	}
	s.presence = presence
	client, active := s.client, s.cancel != nil
	s.mu.Unlock()

	if client != nil {
		status := soulseek.UserStatusOnline
		if presence == PresenceAway {
			status = soulseek.UserStatusAway
		}
		if err := client.SetStatus(status); err != nil {
			_ = client.Close()
			s.wakeReconnect()
		}
		return nil
	}
	if active {
		s.wakeReconnect()
		return nil
	}
	return s.startSessionLifecycle()
}

// startSessionLifecycle requires lifecycleMu.
func (s *Service) startSessionLifecycle() error {
	s.mu.Lock()
	if s.closed || s.shuttingDown {
		s.mu.Unlock()
		return ErrClosed
	}
	if s.runCtx == nil {
		s.mu.Unlock()
		return ErrNotStarted
	}
	if s.cancel != nil {
		s.mu.Unlock()
		s.wakeReconnect()
		return nil
	}
	select {
	case <-s.reconnectWake:
	default:
	}
	ctx, cancel := context.WithCancel(s.runCtx)
	s.ctx, s.cancel = ctx, cancel
	s.status, s.lastErr = StatusConnecting, ""
	s.sessionWG.Add(1)
	s.mu.Unlock()

	s.resumeDownloads()
	go s.reconnectLoop(ctx)
	s.sessionWG.Add(1)
	go s.retryDownloadsLoop(ctx)
	return nil
}

// stopSessionLifecycle requires lifecycleMu and preserves partial downloads.
func (s *Service) stopSessionLifecycle(offline bool) {
	s.uploadMu.Lock()
	s.mu.Lock()
	s.retireUploadsLocked()
	s.retireCommunityLocked()
	cancel, client, mapping := s.cancel, s.client, s.mapping
	s.ctx, s.cancel, s.client, s.mapping = nil, nil, nil, nil
	s.wishlistServerInterval = 0
	s.requeueDownloads = cancel != nil
	s.status, s.lastErr = StatusStopped, ""
	if offline {
		s.presence = PresenceOffline
	}
	s.mu.Unlock()
	s.wakeWishlist()
	if cancel != nil {
		cancel()
	}
	s.closePortMapping(mapping)
	if client != nil {
		_ = client.Close()
	}
	s.uploadMu.Unlock()
	if cancel != nil {
		s.sessionWG.Wait()
		s.downloadWG.Wait()
	}
	s.mu.Lock()
	s.requeueDownloads = false
	s.mu.Unlock()
}

func uploadPolicy(c config.Config) soulseek.UploadPolicy {
	return soulseek.UploadPolicy{MaxQueuedFilesPerUser: c.Uploads.MaxQueuedFilesPerUser, MaxQueuedBytesPerUser: c.Uploads.MaxQueuedBytesPerUser, Scheduling: string(c.Uploads.Scheduling), BytesPerSecond: int64(c.Bandwidth.ActiveProfileLimits().UploadSpeedLimitKiB) * 1024, PerTransfer: c.Uploads.LimitScope == config.UploadLimitPerTransfer, SlotBandwidthBytesPerSecond: int64(c.Uploads.SlotBandwidthKiB) * 1024}
}

func downloadLimit(c config.Config) int64 {
	return int64(c.Bandwidth.ActiveProfileLimits().DownloadSpeedLimitKiB) * 1024
}

func browseLimits(c config.Config) soulseek.BrowseLimits {
	return soulseek.BrowseLimits{
		MaxEntries:          c.Browse.MaxEntries,
		MaxCompressedSize:   c.Browse.MaxCompressedMiB << 20,
		MaxDecompressedSize: c.Browse.MaxDecompressedMiB << 20,
	}
}

func incomingSearchPolicy(c config.Config) soulseek.IncomingSearchPolicy {
	return soulseek.IncomingSearchPolicy{
		Respond:        c.Search.RespondToIncomingSearches,
		MinimumLength:  c.Search.MinimumIncomingSearchLength,
		MaximumResults: c.Search.MaximumIncomingSearchResults,
	}
}

func newUploadManager(c config.Config) *soulseek.UploadManager {
	uploads := soulseek.NewUploadManager(c.UploadSlots)
	uploads.Configure(uploadPolicy(c))
	return uploads
}
func (s *Service) connectOnce(ctx context.Context) error {
	s.event(slog.LevelInfo, "session_connect_started", nil)
	s.mu.RLock()
	if s.ctx != ctx || s.shuttingDown {
		s.mu.RUnlock()
		return context.Canceled
	}
	cfg, idx := s.cfg, s.shares
	portFile, port, openMapping := s.listenPortFile, s.listenPort, s.portMapOpen
	s.mu.RUnlock()
	if portFile != "" {
		if port == 0 {
			return ErrListenPortUnavailable
		}
		var err error
		cfg.Soulseek.ListenAddr, err = listenAddressWithPort(cfg.Soulseek.ListenAddr, port)
		if err != nil {
			return err
		}
	}
	searchPolicy := incomingSearchPolicy(cfg)
	s.mu.Lock()
	if s.closed || s.shuttingDown || s.ctx != ctx || s.presence == PresenceOffline {
		s.mu.Unlock()
		return context.Canceled
	}
	if err := s.loadCommunityLocked(ctx); err != nil {
		s.mu.Unlock()
		return err
	}
	if err := s.recoverCommunityOutbox(ctx, accountKey(cfg)); err != nil {
		s.mu.Unlock()
		return err
	}
	s.uploadEpoch++
	epoch := s.uploadEpoch
	if s.uploadAccounts == nil {
		s.uploadAccounts = map[uint64]string{}
	}
	s.uploadAccounts[epoch] = accountKey(cfg)
	identity := CommunityIdentity{Account: accountKey(cfg), Daemon: s.community.identity.Daemon, Session: epoch}
	description := s.community.discovery.description
	s.mu.Unlock()
	uploadsReady := make(chan struct{})
	connected := false
	defer func() {
		if !connected {
			close(uploadsReady)
		}
	}()
	networkLogger := s.logger()
	if networkLogger != nil {
		networkLogger = networkLogger.With("session_id", epoch)
	}
	client := soulseek.NewClient(soulseek.ClientConfig{
		Logger:  networkLogger,
		Address: cfg.Soulseek.Server, Username: cfg.Soulseek.Username, Password: cfg.Soulseek.Password,
		ListenAddr: cfg.Soulseek.ListenAddr, NetworkInterface: cfg.Soulseek.NetworkInterface, ServerMTU: cfg.Soulseek.ServerMTU,
		Share: idx, Uploads: newUploadManager(cfg), IncomingSearch: &searchPolicy,
		SharePolicy: func(username string, address netip.Addr) soulseek.SharePermission {
			return s.communitySharePermission(epoch, identity.Account, username, address)
		},
		UploadsReady:                uploadsReady,
		DownloadLimitBytesPerSecond: downloadLimit(cfg),
		BrowseLimits:                browseLimits(cfg),
		UploadAccepted:              func(event soulseek.TransferEvent) error { return s.uploadAccepted(epoch, event) },
		DownloadOffered:             func(offer *soulseek.DownloadOffer) error { return s.queueReceivedOffer(identity, epoch, offer) },
		UploadRejected:              func(event soulseek.TransferEvent) { s.uploadRejected(epoch, event) },
		UploadUpdate:                func(event soulseek.TransferEvent) { s.uploadUpdate(epoch, event) },
		UploadStreamStart:           func(event soulseek.TransferEvent) { s.uploadStreamStart(epoch, event) },
		SocialUpdate: func(ctx context.Context, message soulseek.SocialMessage) error {
			return s.communityUpdate(ctx, identity, message)
		},
	})
	if err := client.SetSelfDescription(description); err != nil {
		_ = client.Close()
		return err
	}
	if err := client.Connect(ctx); err != nil {
		return err
	}

	var mapping portMapping
	if portFile != "" {
		if cfg.Soulseek.NATPMPPortMapping || cfg.Soulseek.UPnPPortMapping {
			s.event(slog.LevelInfo, "port_mapping_skipped", nil, slog.String("reason", "listen_port_file"))
		}
	} else if cfg.Soulseek.NetworkInterface != "" {
		if cfg.Soulseek.NATPMPPortMapping || cfg.Soulseek.UPnPPortMapping {
			s.event(slog.LevelInfo, "port_mapping_skipped", nil, slog.String("reason", "network_interface"))
		}
	} else if cfg.Soulseek.NATPMPPortMapping || cfg.Soulseek.UPnPPortMapping {
		opened, err := openMapping(ctx, client.ListenPort(), cfg.Soulseek.NATPMPPortMapping, cfg.Soulseek.UPnPPortMapping, func(port uint16) {
			if err := client.SetAdvertisedPort(port); err != nil {
				s.event(slog.LevelWarn, "port_mapping_advertise_failed", err, slog.Uint64("external_port", uint64(port)))
			}
		})
		if err != nil {
			s.event(slog.LevelWarn, "port_mapping_open_failed", err)
		} else {
			mapping = opened
		}
	}
	if err := client.Login(ctx); err != nil {
		s.event(slog.LevelWarn, "session_login_failed", err)
		s.closePortMapping(mapping)
		_ = client.Close()
		return err
	}
	s.mu.Lock()
	if s.closed || s.shuttingDown || s.ctx != ctx || s.presence == PresenceOffline {
		s.mu.Unlock()
		s.closePortMapping(mapping)
		_ = client.Close()
		return context.Canceled
	}
	if s.presence == PresenceAway {
		if err := client.SetStatus(soulseek.UserStatusAway); err != nil {
			s.mu.Unlock()
			s.closePortMapping(mapping)
			_ = client.Close()
			return err
		}
	}
	// Login may have overlapped a successful Settings save.
	client.ConfigureUploads(uploadPolicy(s.cfg))
	client.ConfigureDownloadLimit(downloadLimit(s.cfg))
	client.ConfigureIncomingSearch(incomingSearchPolicy(s.cfg))
	client.ConfigureBrowseLimits(browseLimits(s.cfg))
	if err := client.SetSelfDescription(s.community.discovery.description); err != nil {
		s.mu.Unlock()
		s.closePortMapping(mapping)
		_ = client.Close()
		return err
	}
	s.community.discovery.written = map[string]string{}
	s.client, s.mapping = client, mapping
	s.uploadRecoveryReady = uploadsReady
	s.community.identity, s.community.online = identity, true
	s.applyUploadUserPoliciesLocked()
	s.community.beginRooms()
	s.community.revision++
	idx = s.shares
	s.status, s.lastErr = StatusConnected, ""
	s.mu.Unlock()
	s.event(slog.LevelInfo, "session_connected", nil, slog.String("public_ip", client.PublicIP()), slog.Uint64("advertised_port", uint64(client.PublicPort())))
	client.SetShareIndex(idx)
	connected = true
	return nil
}

func (s *Service) closePortMapping(mapping portMapping) {
	if mapping != nil {
		if err := mapping.Close(); err != nil {
			s.event(slog.LevelWarn, "port_mapping_remove_failed", err)
		}
	}
}

func (s *Service) setSessionStatus(ctx context.Context, status Status, message string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx != ctx || s.shuttingDown {
		return false
	}
	s.status, s.lastErr = status, message
	return true
}

func (s *Service) reconnectLoop(ctx context.Context) {
	defer s.sessionWG.Done()
	backoff, delay := time.Second, time.Duration(0)
	for {
		if delay > 0 {
			s.event(slog.LevelWarn, "session_reconnect_scheduled", nil, slog.Int64("delay_ms", delay.Milliseconds()))
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-s.reconnectWake:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				backoff = time.Second
			case <-timer.C:
			}
			delay = 0
		}

		s.mu.RLock()
		client, mapping, current := s.client, s.mapping, s.ctx == ctx && !s.shuttingDown
		ready, epoch := s.uploadRecoveryReady, s.uploadEpoch
		s.mu.RUnlock()
		if !current || ctx.Err() != nil {
			return
		}

		var err error
		if client == nil {
			err = s.connectOnce(ctx)
		} else {
			eventCtx, stopEvents := context.WithCancel(ctx)
			eventsDone := make(chan struct{})
			go func() { s.consumeClientEvents(eventCtx, client); close(eventsDone) }()
			recoveryDone := make(chan struct{})
			go func() {
				defer close(recoveryDone)
				if ready != nil {
					defer close(ready)
				}
				s.recoverUploads(client, epoch)
			}()
			err = client.Run(ctx)
			s.mu.Lock()
			if s.client == client {
				s.retireCommunityLocked()
			}
			s.mu.Unlock()
			s.event(slog.LevelWarn, "session_disconnected", err)
			stopEvents()
			<-eventsDone
			s.closePortMapping(mapping)
			s.uploadMu.Lock()
			s.mu.Lock()
			if s.client == client {
				s.retireUploadsLocked()
				s.client, s.mapping = nil, nil
				s.wishlistServerInterval = 0
			}
			s.mu.Unlock()
			_ = client.Close()
			s.uploadMu.Unlock()
			<-recoveryDone
			s.wakeWishlist()
		}
		if err == nil {
			backoff = time.Second
			continue
		}
		if ctx.Err() != nil {
			return
		}

		message := s.safeError(err)
		if isPermanentLoginError(err) {
			s.event(slog.LevelError, "session_login_rejected", err)
			if !s.setSessionStatus(ctx, StatusError, message) {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-s.reconnectWake:
			}
			if !s.setSessionStatus(ctx, StatusConnecting, "") {
				return
			}
			backoff = time.Second
			continue
		}
		if !s.setSessionStatus(ctx, StatusReconnecting, message) {
			return
		}
		delay = backoff
		if backoff < time.Minute {
			backoff = min(2*backoff, time.Minute)
		}
	}
}

func isPermanentLoginError(err error) bool {
	x := strings.ToLower(errString(err))
	return strings.Contains(x, "invalid") && strings.Contains(x, "credential") || strings.Contains(x, "password") || strings.Contains(x, "same user") || strings.Contains(x, "already logged") || strings.Contains(x, "kicked")
}
func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
func (s *Service) safeError(err error) string {
	x := errString(err)
	s.mu.RLock()
	p := s.cfg.Soulseek.Password
	s.mu.RUnlock()
	if p != "" {
		x = strings.ReplaceAll(x, p, "[redacted]")
	}
	return x
}

func (s *Service) Close() error {
	s.scanCancel()
	// Cancel the daemon lifetime before waiting for a config mutation, so a
	// blocked scan can always unblock shutdown.
	s.mu.RLock()
	runCancel := s.runCancel
	s.mu.RUnlock()
	if runCancel != nil {
		runCancel()
	}
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.retireUploadsLocked()
	s.retireCommunityLocked()
	s.closed = true
	s.requeueDownloads = s.cancel != nil
	runCancel, cancel, client, mapping := s.runCancel, s.cancel, s.client, s.mapping
	s.runCtx, s.runCancel, s.ctx, s.cancel, s.client, s.mapping = nil, nil, nil, nil, nil, nil
	s.status, s.presence = StatusStopped, PresenceOffline
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.closePortMapping(mapping)
	if client != nil {
		_ = client.Close()
	}
	if runCancel != nil {
		runCancel()
	}
	s.sessionWG.Wait()
	s.downloadWG.Wait()
	s.wg.Wait()
	s.mu.Lock()
	if s.telemetry != nil {
		for id := range s.telemetry.attempts {
			s.statsStateLocked(id, "interrupted")
		}
	}
	s.mu.Unlock()
	flushCtx, flushCancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := s.flushStatsContext(flushCtx)
	flushCancel()
	s.event(slog.LevelInfo, "daemon_stopped", err)
	if s.diagnostics != nil {
		s.diagnostics.Close()
		select {
		case <-s.diagnostics.Done():
		default:
			// A timed-out writer still owns its files. Do not let another daemon
			// recover/rotate them before it exits (or this process terminates).
			if s.stateDB != nil {
				go func() { <-s.diagnostics.Done(); _ = s.stateDB.Close() }()
			}
			return err
		}
	}
	if s.stateDB != nil {
		err = errors.Join(err, s.stateDB.Close())
	}
	return err
}

func (s *Service) Search(ctx context.Context, query, expression string, users ...string) (SearchPage, error) {
	return s.SearchScoped(ctx, ScopedSearchRequest{Query: query, Filter: expression, Usernames: users})
}

func sortSearchResults(results []SearchResult) {
	sort.SliceStable(results, func(i, j int) bool {
		if results[i].Public != results[j].Public {
			return results[i].Public
		}
		if results[i].SlotFree != results[j].SlotFree {
			return results[i].SlotFree
		}
		if results[i].Queue != results[j].Queue {
			return results[i].Queue < results[j].Queue
		}
		if results[i].Speed != results[j].Speed {
			return results[i].Speed > results[j].Speed
		}
		return results[i].Size < results[j].Size
	})
}

// searchPageHeader copies a search's context into an empty page.
func searchPageHeader(search Search) SearchPage {
	page := SearchPage{SearchContext: search.SearchContext, Usernames: slices.Clone(search.Usernames[:min(len(search.Usernames), 200)]), ID: search.ID, Query: search.Query}
	page.Rooms = slices.Clone(search.Rooms[:min(len(search.Rooms), 200)])
	page.TargetsTruncated = len(search.Usernames) > 200 || len(search.Rooms) > 200
	return page
}

func filteredSearchPage(search Search, filter searchFilter, cursor int) SearchPage {
	results := make([]SearchResult, 0, len(search.Results))
	for _, result := range search.Results {
		if filter.matches(result) {
			results = append(results, result)
		}
	}
	cursor = max(0, min(cursor, len(results)))
	end := min(cursor+searchPageSize, len(results))
	page := searchPageHeader(search)
	page.Results, page.Cursor, page.Total, page.FoundTotal = append([]SearchResult(nil), results[cursor:end]...), cursor, len(results), len(search.Results)
	if end < len(results) {
		page.NextCursor = end
	}
	return page
}

func searchPage(search Search, cursor int, expression string) (SearchPage, error) {
	filter, err := parseSearchFilter(expression)
	if err != nil {
		return SearchPage{}, err
	}
	return filteredSearchPage(search, filter, cursor), nil
}

func (s *Service) SearchPage(id string, cursor int, expression string) (SearchPage, error) {
	filter, err := parseSearchFilter(expression)
	if err != nil {
		return SearchPage{}, err
	}
	s.searchMu.Lock()
	defer s.searchMu.Unlock()
	st, ok := s.searches[id]
	if !ok {
		return SearchPage{}, ErrSearchNotFound
	}
	return s.pageLocked(st, expression, filter, cursor, time.Now()), nil
}

func (s *Service) Browse(ctx context.Context, username, path string) ([]soulseek.ShareEntry, error) {
	s.mu.RLock()
	client := s.client
	s.mu.RUnlock()
	if client == nil {
		return nil, ErrNotStarted
	}
	return client.BrowseUser(ctx, username, path)
}
func (s *Service) BrowseLocal(path string) ([]soulseek.ShareEntry, error) {
	s.mu.RLock()
	idx := s.shares
	s.mu.RUnlock()
	return idx.Browse(path)
}

func folderDownloadItems(req FolderDownloadRequest, entries []soulseek.ShareEntry) ([]DownloadItem, error) {
	folder, err := soulseek.NormalizePath(req.Folder)
	if err != nil {
		return nil, err
	}
	folderLower := strings.ToLower(folder)
	prefix := folderLower + "/"
	seen := make(map[string]bool)
	var items []DownloadItem
	for _, entry := range entries {
		name, err := soulseek.NormalizePath(entry.Name)
		if err != nil {
			return nil, err
		}
		nameLower := strings.ToLower(name)
		if nameLower != folderLower && !strings.HasPrefix(nameLower, prefix) {
			return nil, fmt.Errorf("daemon: folder response entry outside %q", folder)
		}
		if entry.Directory || seen[name] || (!req.Recursive && !strings.EqualFold(path.Dir(name), folder)) {
			continue
		}
		seen[name] = true
		items = append(items, DownloadItem{Filename: name, Size: entry.Size})
	}
	if len(items) == 0 {
		return nil, errors.New("daemon: folder contains no downloadable files")
	}
	if err := setFolderDestinations(items, folder, req.Destination); err != nil {
		return nil, err
	}
	return items, nil
}

func withoutExistingFolderDownloads(items []DownloadItem, downloads []Download, username, downloadDir, defaultDownloadDir string) []DownloadItem {
	existing := make(map[string]bool)
	for _, download := range downloads {
		root := download.DownloadDir
		if root == "" {
			root = defaultDownloadDir
		}
		if strings.EqualFold(download.Username, username) && filepath.Clean(root) == filepath.Clean(downloadDir) {
			if name, err := soulseek.NormalizePath(download.Filename); err == nil {
				existing[name] = true
			}
		}
	}
	return slices.DeleteFunc(items, func(item DownloadItem) bool { return existing[item.Filename] })
}

func (s *Service) QueueFolder(ctx context.Context, req FolderDownloadRequest) ([]Download, error) {
	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" {
		return nil, errors.New("daemon: download username is required")
	}
	folder, err := soulseek.NormalizePath(req.Folder)
	if err != nil {
		return nil, err
	}
	req.Folder = folder
	if err := setFolderDestinations(nil, folder, req.Destination); err != nil {
		return nil, err
	}
	folders := []string{folder}
	seen := map[string]bool{strings.ToLower(folder): true}
	if req.Recursive {
		prefix := strings.ToLower(folder) + "/"
		for _, subfolder := range req.Subfolders {
			subfolder, err = soulseek.NormalizePath(subfolder)
			if err != nil {
				return nil, err
			}
			key := strings.ToLower(subfolder)
			if key != strings.ToLower(folder) && !strings.HasPrefix(key, prefix) {
				return nil, fmt.Errorf("daemon: subfolder outside %q", folder)
			}
			if !seen[key] {
				seen[key] = true
				folders = append(folders, subfolder)
			}
		}
	}
	entries := make([]soulseek.ShareEntry, 0, len(req.Files))
	for _, file := range req.Files {
		entries = append(entries, soulseek.ShareEntry{Name: file.Filename, Size: file.Size})
	}
	type browseResult struct {
		entries []soulseek.ShareEntry
		err     error
	}
	jobs := make(chan string, len(folders))
	results := make(chan browseResult, len(folders))
	for _, folder := range folders {
		jobs <- folder
	}
	close(jobs)
	for range min(4, len(folders)) {
		go func() {
			for folder := range jobs {
				response, browseErr := s.Browse(ctx, req.Username, folder)
				results <- browseResult{response, browseErr}
			}
		}()
	}
	var browseErr error
	for range folders {
		result := <-results
		if result.err != nil {
			if browseErr == nil {
				browseErr = result.err
			}
			continue
		}
		entries = append(entries, result.entries...)
	}
	items, err := folderDownloadItems(req, entries)
	if err != nil {
		if browseErr != nil && len(req.Files) == 0 {
			return nil, browseErr
		}
		return nil, err
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Filename < items[j].Filename })
	s.mu.RLock()
	downloadDir := strings.TrimSpace(req.DownloadDir)
	if downloadDir == "" {
		downloadDir = s.cfg.DownloadDir
	}
	items = withoutExistingFolderDownloads(items, s.journal.Downloads, req.Username, downloadDir, s.cfg.DownloadDir)
	s.mu.RUnlock()
	if len(items) == 0 {
		return nil, nil
	}
	return s.QueueDownloads([]DownloadRequest{{Username: req.Username, DownloadDir: req.DownloadDir, Files: items}})
}

func (s *Service) QueueDownloads(reqs []DownloadRequest) ([]Download, error) {
	return s.queueDownloads(context.Background(), reqs, nil)
}

// A browse selection is checked under the same lock as durable admission.
func (s *Service) queueDownloads(ctx context.Context, reqs []DownloadRequest, source *loadedBrowse) ([]Download, error) {
	return s.queueDownloadsWithOffer(ctx, reqs, source, nil)
}

func (s *Service) queueDownloadsWithOffer(ctx context.Context, reqs []DownloadRequest, source *loadedBrowse, received *receivedOffer) ([]Download, error) {
	s.mu.Lock()
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if source != nil {
		current, ok := s.browses[source.username]
		if !ok || current.result.Revision != source.result.Revision || current.snapshot != source.snapshot {
			s.mu.Unlock()
			return nil, ErrBrowseRevision
		}
	}
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	if received != nil {
		var err error
		reqs, err = s.prepareReceivedRequestLocked(ctx, received)
		if err != nil {
			s.mu.Unlock()
			return nil, err
		}
	}
	matcher, err := downloadMatcher(s.cfg)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	autoClearFiltered := s.cfg.Downloads.AutoClearFiltered
	now := time.Now().UTC()
	out := []Download{}
	sequence := s.seq
	for _, req := range reqs {
		if strings.TrimSpace(req.Username) == "" {
			s.mu.Unlock()
			return nil, errors.New("daemon: download username is required")
		}
		root := strings.TrimSpace(req.DownloadDir)
		if root == "" {
			root = s.cfg.DownloadDir
		}
		for _, item := range req.Files {
			name, err := soulseek.NormalizePath(item.Filename)
			if err != nil {
				s.mu.Unlock()
				return nil, err
			}
			if item.Offset > item.Size {
				s.mu.Unlock()
				return nil, soulseek.ErrMalformed
			}
			dest := item.Destination
			if dest == "" {
				dest = safeSegment(req.Username) + "/" + name
			} else if err := validateDownloadDestination(dest); err != nil {
				s.mu.Unlock()
				return nil, err
			}
			if _, err := soulseek.SafeJoin(root, dest); err != nil {
				s.mu.Unlock()
				return nil, err
			}
			if sequence == ^uint64(0) {
				s.mu.Unlock()
				return nil, errors.New("download ID sequence exhausted")
			}
			sequence++
			state, reason := "queued", ""
			if item.Offset > 0 {
				state = "incomplete"
			}
			if matcher.DownloadExcluded(name) {
				state, reason = "filtered", "Matched download filter"
			}
			out = append(out, Download{ID: fmt.Sprintf("d-%d", sequence), Username: req.Username, Filename: strings.ReplaceAll(name, "/", "\\"), Size: item.Size, Offset: item.Offset, DownloadDir: root, Destination: dest, State: state, Error: reason, CreatedAt: now, UpdatedAt: now})
			if received != nil {
				out[len(out)-1].ID = fmt.Sprintf("d-received-%d", sequence)
				out[len(out)-1].StatsAccount = received.identity.Account
			}
		}
	}
	previous := s.journal
	previousSeq := s.seq
	previousPending := []stats.Event(nil)
	if s.telemetry != nil {
		previousPending = slices.Clone(s.telemetry.pending)
	}
	s.seq, s.journal.DownloadSequence = sequence, sequence
	s.journal.Downloads = append(slices.Clone(s.journal.Downloads), out...)
	for _, d := range out {
		event := stats.Event{Account: accountKey(s.cfg), TransferID: d.ID, Peer: d.Username, Direction: "download", Kind: d.State, Filename: d.Filename, Destination: d.Destination}
		s.statsEventLocked(event)
	}
	dirty := make(map[string]bool, len(out))
	for _, d := range out {
		dirty[d.ID] = true
	}
	err = s.commitLockedFor(ctx, dirty, func(q *db.Queries) error {
		for _, d := range out {
			if err := q.UpsertDownload(ctx, downloadParams(d)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		s.journal, s.seq = previous, previousSeq
		if s.telemetry != nil {
			s.telemetry.pending = previousPending
		}
		s.mu.Unlock()
		return nil, err
	}
	for _, d := range out {
		s.transfers[d.ID] = Transfer{ID: d.ID, Username: d.Username, Filename: d.Filename, Direction: "download", State: d.State, Done: d.Offset, Total: d.Size, Error: d.Error}
		if received != nil && d.State != "filtered" {
			if s.receivedOffers == nil {
				s.receivedOffers = make(map[string]*soulseek.DownloadOffer)
			}
			s.receivedOffers[d.ID] = received.offer
			if s.receivedAddresses == nil {
				s.receivedAddresses = make(map[string]netip.Addr)
			}
			s.receivedAddresses[d.ID] = received.offer.Address()
		}
	}
	s.mu.Unlock()
	for _, d := range out {
		s.startDownload(d.ID)
	}
	if autoClearFiltered {
		for _, d := range out {
			if d.State != "filtered" {
				continue
			}
			if err := s.clearDownloadState(d.ID, "filtered"); err != nil {
				s.event(slog.LevelWarn, "download_filtered_clear_failed", err)
			}
		}
	}
	return out, nil
}

// Persistence is row-oriented; there is intentionally no JSON journal writer.
func (s *Service) Downloads() []Download {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]Download(nil), s.journal.Downloads...)
}
func (s *Service) Transfers() []Transfer {
	now := time.Now()
	s.mu.RLock()
	client := s.client
	transfers := s.transferValuesLocked(now)
	s.mu.RUnlock()
	addDownloadWaits(transfers, client, now)
	return transfers
}
func (s *Service) TransferAction(id, action string) error {
	if strings.HasPrefix(id, "upload:") {
		result, err := s.UploadAction(UploadActionRequest{Action: strings.ToLower(action), IDs: []string{id}})
		if err != nil {
			return err
		}
		if len(result.Errors) > 0 {
			return errors.New(result.Errors[0].Error)
		}
		return nil
	}
	// Serialize stop/resume with each other and session shutdown. A stopped
	// worker must release its file before it can be resumed or cleared.
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if strings.EqualFold(action, "clear") {
		if err := s.flushStats(); err != nil {
			return err
		}
	}
	return s.downloadActionLifecycle(id, action)
}

// DownloadAction applies one action to many downloads: one request, one
// lifecycle lock and one statistics flush, instead of one of each per file.
func (s *Service) DownloadAction(req DownloadActionRequest) (DownloadActionResult, error) {
	action := strings.ToLower(req.Action)
	switch action {
	case "pause", "cancel", "retry", "resume", "clear":
	default:
		return DownloadActionResult{}, fmt.Errorf("%w: unsupported download action %q", ErrInvalidAction, req.Action)
	}
	result := DownloadActionResult{Errors: []DownloadActionError{}}
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if action == "clear" {
		if err := s.flushStats(); err != nil {
			return result, err
		}
	}
	for _, id := range req.IDs {
		err := s.downloadActionLifecycle(id, action)
		switch {
		case err == nil:
			result.Changed++
		case errors.Is(err, os.ErrNotExist):
			result.Skipped++
		case errors.Is(err, ErrClosed):
			return result, err
		default:
			result.Errors = append(result.Errors, DownloadActionError{ID: id, Error: s.safeError(err)})
		}
	}
	return result, nil
}

// downloadActionLifecycle applies action to one download. Caller holds
// lifecycleMu and has flushed statistics for clear.
func (s *Service) downloadActionLifecycle(id, action string) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrClosed
	}
	if i := s.downloadIndexLocked(id); i >= 0 {
		d := &s.journal.Downloads[i]
		start := false
		previousState := d.State
		previous := s.snapshotLocked(id)
		switch strings.ToLower(action) {
		case "pause", "cancel":
			if d.State == "finalizing" {
				s.mu.Unlock()
				return errors.New("daemon: download is finishing")
			}
			if d.State == "completed" {
				s.mu.Unlock()
				if strings.EqualFold(action, "pause") {
					return nil
				}
				return errors.New("daemon: download already completed")
			}
			d.State = "paused"
			if strings.EqualFold(action, "cancel") {
				d.State = "cancelled"
			}
			d.Error, d.RetryAt = "", time.Time{}
		case "retry", "resume":
			if s.downloadCancels[id] != nil {
				s.mu.Unlock()
				return nil
			}
			if d.State != "paused" && d.State != "cancelled" && d.State != "failed" && d.State != "retrying" && d.State != "filtered" {
				s.mu.Unlock()
				return nil
			}
			matcher, err := downloadMatcher(s.cfg)
			if err != nil {
				s.mu.Unlock()
				return err
			}
			d.State, d.Error, d.RetryAt = "queued", "", time.Time{}
			if !d.FilterBypass && matcher.DownloadExcluded(d.Filename) {
				d.State, d.Error = "filtered", "Matched download filter"
			} else {
				start = true
			}
		case "clear":
			if d.State == "running" || d.State == "finalizing" || d.State == "queued" || d.State == "incomplete" || s.downloadCancels[id] != nil {
				s.mu.Unlock()
				return errors.New("daemon: active download cannot be cleared")
			}
			if err := os.Remove(incompletePath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
				s.mu.Unlock()
				return err
			}
			if err := s.deleteDownloadLocked(id); err != nil {
				s.restoreLocked(previous)
				s.mu.Unlock()
				return err
			}
			s.journal.Downloads = append(s.journal.Downloads[:i], s.journal.Downloads[i+1:]...)
			delete(s.transfers, id)
			s.forgetTransferLocked(id)
			s.mu.Unlock()
			return nil
		default:
			s.mu.Unlock()
			return fmt.Errorf("daemon: unsupported transfer action %q", action)
		}
		d.UpdatedAt = time.Now().UTC()
		if tr := s.transfers[id]; tr.ID != "" {
			tr.State, tr.Error, tr.Queue = d.State, d.Error, 0
			s.transfers[id] = tr
			s.stopTransferLocked(id)
		}
		done := s.downloadDone[id]
		if done == nil && (strings.EqualFold(action, "pause") || strings.EqualFold(action, "cancel")) {
			s.statsStateLocked(id, d.State)
		}
		if d.State == "filtered" && previousState != "filtered" {
			event := s.statsTemplateLocked(id)
			event.Kind = stats.KindFiltered
			s.statsEventLocked(event)
		}
		if d.State == "filtered" && s.cfg.Downloads.AutoClearFiltered {
			if err := s.deleteDownloadLocked(id); err != nil {
				s.restoreLocked(previous)
				s.mu.Unlock()
				return err
			}
			s.journal.Downloads = append(s.journal.Downloads[:i], s.journal.Downloads[i+1:]...)
			delete(s.transfers, id)
			s.forgetTransferLocked(id)
			s.mu.Unlock()
			return nil
		}
		err := s.persistDownloadLocked(*d)
		if err != nil {
			s.restoreLocked(previous)
		} else if strings.EqualFold(action, "pause") || strings.EqualFold(action, "cancel") {
			if cancel := s.downloadCancels[id]; cancel != nil {
				cancel()
			}
		}
		s.mu.Unlock()
		if done != nil {
			<-done
		}
		if start && err == nil {
			s.startDownload(id)
		}
		return err
	}
	defer s.mu.Unlock()
	return os.ErrNotExist
}
func (s *Service) Shares() []config.Share {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]config.Share(nil), s.cfg.Shares...)
}
func (s *Service) mutateShares(candidate []config.Share, next config.Config) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrClosed
	}
	s.stopShareWatcherLocked()
	generation := s.shareWatchGeneration
	runCtx := s.runCtx
	configPath := s.configPath
	s.mu.Unlock()
	if runCtx == nil {
		runCtx = context.Background()
	}
	err := s.runShareScan(runCtx, candidate, next.ShareExclusions, generation, false, nil, func(index *soulseek.ShareIndex) error {
		s.mu.Lock()
		if s.closed || s.scanCtx.Err() != nil || s.shareWatchGeneration != generation {
			s.mu.Unlock()
			return errShareScanDiscarded
		}
		s.mu.Unlock()
		if err := next.Save(configPath); err != nil {
			return err
		}
		s.mu.Lock()
		s.cfg, s.shares = next, index
		s.shareIndexRevision++
		client := s.client
		s.restartShareWatcherLocked()
		s.mu.Unlock()
		if client != nil {
			client.SetShareIndex(index)
		}
		s.persistShareIndex(index)
		return nil
	})
	s.mu.Lock()
	if err != nil && !s.closed && s.shareWatchGeneration == generation {
		s.restartShareWatcherLocked()
	}
	s.mu.Unlock()
	return err
}

func (s *Service) AddShare(sh config.Share) error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.mu.RLock()
	for _, x := range s.cfg.Shares {
		if x.Name == sh.Name {
			s.mu.RUnlock()
			return errors.New("daemon: duplicate share")
		}
	}
	candidate := append(append([]config.Share(nil), s.cfg.Shares...), sh)
	next := s.cfg
	s.mu.RUnlock()
	next.Shares = candidate
	if err := next.Validate(); err != nil {
		return err
	}
	return s.mutateShares(candidate, next)
}
func (s *Service) RemoveShare(name string) error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.mu.RLock()
	candidate := append([]config.Share(nil), s.cfg.Shares...)
	index := -1
	for i, x := range candidate {
		if x.Name == name {
			index = i
			break
		}
	}
	next := s.cfg
	s.mu.RUnlock()
	if index < 0 {
		return os.ErrNotExist
	}
	candidate = append(candidate[:index], candidate[index+1:]...)
	next.Shares = candidate
	return s.mutateShares(candidate, next)
}
func (s *Service) Rescan() error {
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return ErrClosed
	}
	shares := append([]config.Share(nil), s.cfg.Shares...)
	rules := slices.Clone(s.cfg.ShareExclusions)
	generation := s.shareWatchGeneration
	runCtx := s.runCtx
	s.mu.RUnlock()
	if runCtx == nil {
		runCtx = context.Background()
	}
	return s.runShareScan(runCtx, shares, rules, generation, true, nil, func(index *soulseek.ShareIndex) error {
		return s.publishShareIndex(generation, index)
	})
}

func hotConfigUpdate(old, next config.Config) bool {
	oldSoulseek := old.Soulseek
	oldSoulseek.ConnectOnStartup = next.Soulseek.ConnectOnStartup
	return oldSoulseek == next.Soulseek &&
		slices.Equal(old.Shares, next.Shares) &&
		old.DownloadSlots == next.DownloadSlots &&
		old.UploadSlots == next.UploadSlots
}

func (s *Service) UpdateConfig(c config.Config) (updateErr error) {
	defer func() {
		if updateErr != nil {
			s.event(slog.LevelError, "config_update_failed", updateErr)
		}
	}()
	level, err := config.NormalizeLogLevel(c.Logging.Level)
	if err != nil {
		return err
	}
	c.Logging.Level = level
	c.Bandwidth.Profiles = slices.Clone(c.Bandwidth.Profiles)
	c.Shares = slices.Clone(c.Shares)
	rules, err := config.NormalizeShareExclusions(c.ShareExclusions)
	if err != nil {
		return err
	}
	c.ShareExclusions = rules
	c.Downloads.FilterPatterns, err = config.NormalizeDownloadFilters(c.Downloads.FilterPatterns)
	if err != nil {
		return err
	}
	if err := validateConfig(c); err != nil {
		return err
	}
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	s.mu.Lock()
	if s.closed || s.shuttingDown {
		s.mu.Unlock()
		return ErrClosed
	}
	// Account-scoped settings use their revision/consent-aware endpoints, not
	// the bulk settings snapshot (which may omit or contain stale copies).
	c.Receiving = s.cfg.Receiving
	c.CommunityAway = s.cfg.CommunityAway
	c.CommunityText = s.cfg.CommunityText
	// A stale settings form must not silently reopen a restricted root.
	currentShares := make(map[string]config.Share, len(s.cfg.Shares))
	for _, root := range s.cfg.Shares {
		currentShares[root.Name] = root
	}
	for _, root := range c.Shares {
		if old, ok := currentShares[root.Name]; ok && old.Path == root.Path && (old.Access != root.Access || old.Reveal != root.Reveal) {
			s.mu.Unlock()
			return errors.New("community: share permissions changed; reload settings; use /v1/shares/access to change access")
		}
	}
	reconnect := !hotConfigUpdate(s.cfg, c)
	oldAPIAddr := s.cfg.API.ListenAddr
	if !reconnect && slices.Equal(s.cfg.ShareExclusions, c.ShareExclusions) && s.cfg.AudioMetadata == c.AudioMetadata {
		oldInterval := s.cfg.Search.WishlistIntervalMinutes
		uploadsChanged := uploadPolicy(s.cfg) != uploadPolicy(c)
		uploadUsersChanged := s.cfg.Uploads != c.Uploads
		client := s.client
		err := c.Save(s.configPath)
		if err == nil {
			s.cfg = c
			if uploadUsersChanged {
				s.applyUploadUserPoliciesLocked()
			}
			if !c.Uploads.AutoClearCancelled {
				clear(s.uploadCancelEligible)
			}
		}
		s.mu.Unlock()
		if err == nil {
			s.applyLogLevel(c.Logging.Level)
		}
		if err == nil && uploadsChanged && client != nil {
			client.ConfigureUploads(uploadPolicy(c))
		}
		if err == nil && client != nil {
			client.ConfigureDownloadLimit(downloadLimit(c))
			client.ConfigureIncomingSearch(incomingSearchPolicy(c))
			client.ConfigureBrowseLimits(browseLimits(c))
		}
		if err == nil && oldInterval != c.Search.WishlistIntervalMinutes {
			s.wakeWishlist()
		}
		if err == nil && oldAPIAddr != c.API.ListenAddr {
			if rbErr := s.RebindAPIListener(c.API.ListenAddr); rbErr != nil {
				// The previous listener stays up; the saved config applies on restart.
				s.event(slog.LevelError, "api_rebind_failed", rbErr, slog.String("addr", c.API.ListenAddr))
				return rbErr
			}
		}
		return err
	}
	s.mu.Unlock()

	s.mu.Lock()
	s.stopShareWatcherLocked()
	generation := s.shareWatchGeneration
	runCtx := s.runCtx
	configPath := s.configPath
	active := s.cancel != nil
	s.mu.Unlock()
	if runCtx == nil {
		runCtx = context.Background()
	}
	runCtx = context.WithValue(runCtx, audioSettingKey{}, c.AudioMetadata)
	err = s.runShareScan(runCtx, append([]config.Share(nil), c.Shares...), c.ShareExclusions, generation, false, nil, func(index *soulseek.ShareIndex) error {
		s.mu.Lock()
		if s.closed || s.scanCtx.Err() != nil || s.shareWatchGeneration != generation {
			s.mu.Unlock()
			return errShareScanDiscarded
		}
		s.mu.Unlock()
		if err := c.Save(configPath); err != nil {
			return err
		}
		if active && reconnect {
			s.stopSessionLifecycle(false)
		}
		s.mu.Lock()
		if accountKey(s.cfg) != accountKey(c) {
			// Invalidate at publication, even offline and without a summary poll.
			s.retireCommunityLocked()
			// The next load restores durable preferences with a new generation.
			s.community = communityState{identity: CommunityIdentity{Daemon: s.community.identity.Daemon}}
		}
		s.cfg, s.shares = c, index
		s.applyUploadUserPoliciesLocked()
		if !c.Uploads.AutoClearCancelled {
			clear(s.uploadCancelEligible)
		}
		s.shareIndexRevision++
		if reconnect {
			s.downloadSlots = make(chan struct{}, c.DownloadSlots)
		}
		client := s.client
		s.restartShareWatcherLocked()
		s.mu.Unlock()
		if client != nil {
			client.SetShareIndex(index)
			if client.UploadPolicy() != uploadPolicy(c) {
				client.ConfigureUploads(uploadPolicy(c))
			}
			client.ConfigureDownloadLimit(downloadLimit(c))
			client.ConfigureIncomingSearch(incomingSearchPolicy(c))
			client.ConfigureBrowseLimits(browseLimits(c))
		}
		s.applyLogLevel(c.Logging.Level)
		s.persistShareIndex(index)
		if oldAPIAddr != c.API.ListenAddr {
			if rbErr := s.RebindAPIListener(c.API.ListenAddr); rbErr != nil {
				s.event(slog.LevelError, "api_rebind_failed", rbErr, slog.String("addr", c.API.ListenAddr))
				return rbErr
			}
		}
		return nil
	})
	s.mu.Lock()
	if err != nil && !s.closed && s.shareWatchGeneration == generation {
		s.restartShareWatcherLocked()
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.wakeWishlist()
	if active && reconnect {
		return s.startSessionLifecycle()
	}
	return nil
}

// WatchEOF cancels ctx when r reaches EOF or fails. It is useful for a daemon
// launched as a child with stdin inherited from its parent.
func WatchEOF(ctx context.Context, r io.Reader, cancel context.CancelFunc) {
	go func() {
		var b [1]byte
		for {
			if _, err := r.Read(b[:]); err != nil {
				cancel()
				return
			}
			select {
			case <-ctx.Done():
				return
			default:
			}
		}
	}()
}
func ContextWithEOF(parent context.Context, r io.Reader) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	WatchEOF(ctx, r, cancel)
	return ctx, cancel
}
