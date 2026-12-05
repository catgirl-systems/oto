package soulseek

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var ErrTransferCancelled = errors.New("soulseek: transfer cancelled")

var ErrNotConnected = errors.New("soulseek: not connected")
var ErrUploadFailed = errors.New("remote upload failed")

// DownloadRejectedError keeps a peer's rejection distinct from local/network errors.
type DownloadRejectedError struct{ Reason string }

func (e *DownloadRejectedError) Error() string { return e.Reason }

// NormalizePath accepts only a relative, slash-separated shared path.
func NormalizePath(name string) (string, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	if name == "" || strings.ContainsRune(name, 0) || strings.HasPrefix(name, "/") || (len(name) >= 2 && name[1] == ':') {
		return "", ErrOutsideShare
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return "", ErrOutsideShare
		}
	}
	p := filepath.ToSlash(filepath.Clean(name))
	if p == "." || p == ".." || strings.HasPrefix(p, "../") {
		return "", ErrOutsideShare
	}
	return p, nil
}

// LocalPath maps a peer's wire path to a relative slash path for local use.
// "\" is the only wire separator, so a "/" there is part of a name
func LocalPath(wire string) (string, error) {
	return NormalizePath(strings.ReplaceAll(wire, "/", "_"))
}
func SafeJoin(root, name string) (string, error) {
	p, e := NormalizePath(name)
	if e != nil {
		return "", e
	}
	base, e := filepath.Abs(root)
	if e != nil {
		return "", e
	}
	out := filepath.Join(base, filepath.FromSlash(p))
	// Reject symlink components, including a symlink target outside the root.
	cur := base
	for _, part := range strings.Split(p, "/") {
		cur = filepath.Join(cur, part)
		if st, err := os.Lstat(cur); err == nil && st.Mode()&os.ModeSymlink != 0 {
			return "", ErrOutsideShare
		}
	}
	rel, e := filepath.Rel(base, out)
	if e != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", ErrOutsideShare
	}
	return out, nil
}

// Progress reports bytes copied and the expected total.
type Progress struct {
	Done, Total uint64
	State       string
	Queue       uint32
}
type ProgressFunc func(Progress)

// CopyAtMost copies exactly expected bytes from src to dst, starting at offset.
func CopyAtMost(ctx context.Context, dst io.WriterAt, src io.Reader, expected, offset uint64, progress ProgressFunc) error {
	return copyAtMost(ctx, io.NewOffsetWriter(dst, int64(offset)), src, expected, offset, progress)
}

// progressInterval spaces progress reports. Each report takes the daemon's
// service lock, so reporting every network read would contend with every API
// call at high speed; clients poll once a second anyway.
const progressInterval = 250 * time.Millisecond

func copyAtMost(ctx context.Context, dst io.Writer, src io.Reader, expected, offset uint64, progress ProgressFunc) error {
	if offset > expected {
		return ErrMalformed
	}
	left := expected - offset
	buf := make([]byte, transferBufferSize)
	done := offset
	reported, lastReport := offset, time.Time{}
	report := func() {
		reported, lastReport = done, time.Now()
		progress(Progress{Done: done, Total: expected, State: "running"})
	}
	if progress != nil {
		// Never leave the last bytes unreported: resume offsets and
		// completion read the final count.
		defer func() {
			if done != reported {
				report()
			}
		}()
	}
	for left > 0 {
		select {
		case <-ctx.Done():
			return ErrTransferCancelled
		default:
		}
		n, err := src.Read(buf[:min(uint64(len(buf)), left)])
		if n > 0 {
			written, writeErr := dst.Write(buf[:n])
			if writeErr != nil {
				return writeErr
			}
			if written != n {
				return io.ErrShortWrite
			}
			done += uint64(n)
			left -= uint64(n)
			if progress != nil && (left == 0 || time.Since(lastReport) >= progressInterval) {
				report()
			}
		}
		if left == 0 {
			return nil
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return fmt.Errorf("%w: %w: expected %d bytes, got %d", ErrMalformed, err, expected, done-offset)
		}
	}
	return nil
}

// ReceiveFile safely creates or resumes a file below root and enforces the wire size.
func ReceiveFile(ctx context.Context, root, name string, src io.Reader, expected, offset uint64, progress ProgressFunc) (string, error) {
	p, e := SafeJoin(root, name)
	if e != nil {
		return "", e
	}
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return "", err
	}
	f, e := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0600)
	if e != nil {
		return "", e
	}
	defer f.Close()
	if err := CopyAtMost(ctx, f, src, expected, offset, progress); err != nil {
		return "", err
	}
	if err := f.Truncate(int64(expected)); err != nil {
		return "", err
	}
	return p, nil
}

// SendFile streams a bounded file region and rejects short files.
func SendFile(ctx context.Context, root, name string, dst io.Writer, expected, offset uint64, progress ProgressFunc) error {
	p, e := SafeJoin(root, name)
	if e != nil {
		return e
	}
	st, e := os.Stat(p)
	if e != nil {
		return e
	}
	if st.IsDir() || uint64(st.Size()) != expected || offset > expected {
		return ErrMalformed
	}
	f, e := os.Open(p)
	if e != nil {
		return e
	}
	defer f.Close()
	if _, e = f.Seek(int64(offset), io.SeekStart); e != nil {
		return e
	}
	return copyAtMost(ctx, dst, f, expected, offset, progress)
}

type paceState struct {
	version uint64
	next    time.Time
}

type UploadJob struct {
	User      string
	Request   TransferRequest
	Ready     chan struct{}
	active    bool
	cancelled bool
	released  bool
	pace      paceState
}

const (
	UploadScheduleFIFO          = "fifo"
	UploadScheduleRoundRobin    = "round_robin"
	UploadScheduleRandom        = "random"
	UploadScheduleSmallestFirst = "smallest_first"
)

type UploadPolicy struct {
	Scheduling            string
	BytesPerSecond        int64
	PerTransfer           bool
	MaxQueuedFilesPerUser uint64
	MaxQueuedBytesPerUser uint64
	// SlotBandwidthBytesPerSecond gates slot allocation by measured upload
	// throughput instead of the fixed slot count. Zero leaves slots fixed.
	SlotBandwidthBytesPerSecond int64
}

// UploadManager schedules passive uploads with global slots and one slot per user.
type UploadManager struct {
	mu                    sync.Mutex
	max, active           int
	measuredBPS           int64
	byUser                map[string]int
	outstandingFiles      map[string]uint64
	outstandingBytes      map[string]uint64
	q                     []*UploadJob
	policy                UploadPolicy
	sequence, paceVersion uint64
	served                map[string]uint64
	totalPace             paceState
	paceChanged           chan struct{}
	random                *rand.PCG
	users                 map[string]UploadUserPolicy
	drainDone             chan struct{}
	recovering            bool
	positionSlot          chan struct{}
}

func NewUploadManager(maxSlots int) *UploadManager {
	if maxSlots < 1 {
		maxSlots = 1
	}
	return &UploadManager{max: maxSlots, byUser: make(map[string]int), outstandingFiles: make(map[string]uint64), outstandingBytes: make(map[string]uint64), policy: UploadPolicy{Scheduling: UploadScheduleFIFO}, served: make(map[string]uint64), paceChanged: make(chan struct{}), positionSlot: make(chan struct{}, 1), random: rand.NewPCG(rand.Uint64(), rand.Uint64())}
}

func (m *UploadManager) Configure(policy UploadPolicy) {
	switch policy.Scheduling {
	case UploadScheduleFIFO, UploadScheduleRoundRobin, UploadScheduleRandom, UploadScheduleSmallestFirst:
	default:
		policy.Scheduling = UploadScheduleFIFO
	}
	if policy.BytesPerSecond < 0 {
		policy.BytesPerSecond = 0
	}
	m.mu.Lock()
	m.policy = policy
	m.paceVersion++
	m.totalPace = paceState{}
	close(m.paceChanged)
	m.paceChanged = make(chan struct{})
	m.promote()
	m.mu.Unlock()
}

func (m *UploadManager) Policy() UploadPolicy {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.policy
}

// SetBandwidth records the measured aggregate upload rate and re-evaluates
// bandwidth-driven slot allocation.
func (m *UploadManager) SetBandwidth(bytesPerSecond int64) {
	if bytesPerSecond < 0 {
		bytesPerSecond = 0
	}
	m.mu.Lock()
	m.measuredBPS = bytesPerSecond
	m.promote()
	m.mu.Unlock()
}

// slotAvailable reports whether another upload may start right now.
// m.mu must be held.
func (m *UploadManager) slotAvailable() bool {
	if m.active >= m.max {
		return false
	}
	return m.policy.SlotBandwidthBytesPerSecond <= 0 || m.measuredBPS < m.policy.SlotBandwidthBytesPerSecond
}

// Drain freezes admission and promotion; only jobs already holding slots finish.
// Done is called after upload completion callbacks have persisted their state.
func (m *UploadManager) Drain() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.drainDone == nil {
		m.drainDone = make(chan struct{})
		if m.active == 0 {
			close(m.drainDone)
		}
	}
	return m.drainDone
}

func (m *UploadManager) DrainStatus() (bool, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.drainDone != nil, m.active
}

var (
	ErrTooManyUploadFiles = errors.New("Too many files")
	ErrTooManyUploadBytes = errors.New("Too many megabytes")
	ErrUploadsDraining    = errors.New("Shutting down")
	// Short aliases keep callers independent of the wire wording.
	ErrUploadTooManyFiles = ErrTooManyUploadFiles
	ErrUploadTooManyBytes = ErrTooManyUploadBytes
)

// Enqueue is the historical test/internal API. Production admission uses TryEnqueue.
// EnqueueRestored reserves an already accepted upload without applying the current caps.
func (m *UploadManager) EnqueueRestored(user string, r TransferRequest) *UploadJob {
	j, _ := m.TryEnqueueRestored(user, r)
	return j
}

func (m *UploadManager) TryEnqueueRestored(user string, r TransferRequest) (*UploadJob, error) {
	return m.enqueue(user, r, false)
}
func (m *UploadManager) Enqueue(user string, r TransferRequest) *UploadJob {
	j, _ := m.enqueue(user, r, false)
	return j
}

// TryEnqueue atomically reserves one outstanding file and its full wire size.
func (m *UploadManager) TryEnqueue(user string, r TransferRequest) (*UploadJob, error) {
	return m.enqueue(user, r, true)
}

func (m *UploadManager) enqueue(user string, r TransferRequest, enforce bool) (*UploadJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.drainDone != nil {
		return nil, ErrUploadsDraining
	}
	if m.outstandingFiles[user] == ^uint64(0) {
		return nil, ErrTooManyUploadFiles
	}
	if r.Size > ^uint64(0)-m.outstandingBytes[user] {
		return nil, ErrTooManyUploadBytes
	}
	if enforce && !m.users[user].ExemptLimits {
		if max := m.policy.MaxQueuedFilesPerUser; max != 0 && m.outstandingFiles[user]+1 > max {
			return nil, ErrTooManyUploadFiles
		}
		if max := m.policy.MaxQueuedBytesPerUser; max != 0 && (m.outstandingBytes[user] > max || r.Size > max-m.outstandingBytes[user]) {
			return nil, ErrTooManyUploadBytes
		}
	}
	j := &UploadJob{User: user, Request: r, Ready: make(chan struct{})}
	m.q = append(m.q, j)
	m.outstandingFiles[user]++
	m.outstandingBytes[user] += r.Size
	m.promote()
	return j, nil
}

func (m *UploadManager) nextIndex() int {
	preferred := false
	for _, job := range m.q {
		if !job.cancelled && m.byUser[job.User] == 0 && m.users[job.User].Preferred {
			preferred = true
			break
		}
	}
	eligible := func(job *UploadJob) bool {
		return !job.cancelled && m.byUser[job.User] == 0 && (!preferred || m.users[job.User].Preferred)
	}
	switch m.policy.Scheduling {
	case UploadScheduleSmallestFirst:
		best := -1
		for i, job := range m.q {
			if eligible(job) && (best < 0 || job.Request.Size < m.q[best].Request.Size) {
				best = i
			}
		}
		return best
	case UploadScheduleRoundRobin, UploadScheduleRandom:
		users := make([]string, 0, len(m.q))
		seen := make(map[string]bool, len(m.q))
		for _, job := range m.q {
			if eligible(job) && !seen[job.User] {
				seen[job.User] = true
				users = append(users, job.User)
			}
		}
		if len(users) == 0 {
			return -1
		}
		target := users[0]
		if m.policy.Scheduling == UploadScheduleRandom {
			target = users[rand.New(m.random).IntN(len(users))]
		} else {
			for _, user := range users[1:] {
				if m.served[user] < m.served[target] {
					target = user
				}
			}
		}
		for i, job := range m.q {
			if eligible(job) && job.User == target {
				return i
			}
		}
	default:
		for i, job := range m.q {
			if eligible(job) {
				return i
			}
		}
	}
	return -1
}

func (m *UploadManager) promote() {
	limit := m.max
	if m.policy.SlotBandwidthBytesPerSecond > 0 {
		// Add one slot per measurement so a stale low reading cannot drain the
		// queue, and stop once measured throughput reaches the threshold.
		if m.measuredBPS >= m.policy.SlotBandwidthBytesPerSecond {
			return
		}
		limit = min(m.max, m.active+1)
	}
	for !m.recovering && m.drainDone == nil && len(m.q) > 0 && m.active < limit {
		i := m.nextIndex()
		if i < 0 {
			return
		}
		job := m.q[i]
		m.q = append(m.q[:i], m.q[i+1:]...)
		m.active++
		m.byUser[job.User]++
		m.sequence++
		m.served[job.User] = m.sequence
		job.active = true
		close(job.Ready)
	}
}

// Done releases exactly this job, including a cancelled queue entry.
func (m *UploadManager) Done(job *UploadJob) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if job.released {
		return
	}
	job.released = true
	if job.active {
		m.active--
		m.byUser[job.User]--
		job.active = false
	}
	if m.outstandingFiles[job.User] > 0 {
		m.outstandingFiles[job.User]--
	}
	if m.outstandingBytes[job.User] >= job.Request.Size {
		m.outstandingBytes[job.User] -= job.Request.Size
	} else {
		m.outstandingBytes[job.User] = 0
	}
	for i, queued := range m.q {
		if queued == job {
			m.q = append(m.q[:i], m.q[i+1:]...)
			break
		}
	}
	m.promote()
	if m.drainDone != nil && m.active == 0 {
		select {
		case <-m.drainDone:
		default:
			close(m.drainDone)
		}
	}
}

// CancelJobs prevents promotion of the entire batch before any worker exits.
func (m *UploadManager) CancelJobs(jobs []*UploadJob) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, job := range jobs {
		job.cancelled = true
	}
}

func (m *UploadManager) Wait(ctx context.Context, job *UploadJob) error {
	select {
	case <-job.Ready:
	case <-ctx.Done():
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.drainDone != nil && !job.active && !job.cancelled {
		return ErrUploadsDraining // A frozen queue must not expire during a long drain.
	}
	if ctx.Err() != nil || job.cancelled {
		return ErrTransferCancelled
	}
	return nil
}

func (m *UploadManager) reserve(job *UploadJob, bytes int, now time.Time) (time.Duration, <-chan struct{}) {
	m.mu.Lock()
	defer m.mu.Unlock()
	changed := m.paceChanged
	if bytes <= 0 || m.policy.BytesPerSecond == 0 {
		return 0, changed
	}
	state := &m.totalPace
	if m.policy.PerTransfer {
		state = &job.pace
	}
	if state.version != m.paceVersion {
		*state = paceState{version: m.paceVersion}
	}
	nanos := (int64(bytes)*int64(time.Second) + m.policy.BytesPerSecond - 1) / m.policy.BytesPerSecond
	step := time.Duration(nanos)
	if state.next.Before(now) {
		state.next = now.Add(step)
		return 0, changed
	}
	delay := state.next.Sub(now)
	state.next = state.next.Add(step)
	return delay, changed
}

func (m *UploadManager) chunkSize() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return transferChunkSize(m.policy.BytesPerSecond)
}

// Large buffers keep syscalls and progress callbacks rare at high speed;
// paced uploads use smaller chunks so the limiter stays smooth.
const (
	transferBufferSize = 256 << 10
	pacedChunkLimit    = 128 << 10
)

func transferChunkSize(bytesPerSecond int64) int {
	if bytesPerSecond == 0 {
		return transferBufferSize
	}
	return int(min(max(bytesPerSecond/10, 1024), pacedChunkLimit))
}

type uploadWriter struct {
	ctx     context.Context
	manager *UploadManager
	job     *UploadJob
	dst     io.Writer
}

func (w uploadWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		select {
		case <-w.ctx.Done():
			return written, ErrTransferCancelled
		default:
		}
		n := min(len(p), w.manager.chunkSize())
		for {
			delay, changed := w.manager.reserve(w.job, n, time.Now())
			if delay <= 0 {
				break
			}
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
				break
			case <-changed:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				continue
			case <-w.ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return written, ErrTransferCancelled
			}
			break
		}
		nn, err := w.dst.Write(p[:n])
		written += nn
		p = p[nn:]
		if err != nil {
			return written, err
		}
		if nn != n {
			return written, io.ErrShortWrite
		}
	}
	return written, nil
}

func (m *UploadManager) LimitWriter(ctx context.Context, job *UploadJob, dst io.Writer) io.Writer {
	return uploadWriter{ctx: ctx, manager: m, job: job, dst: dst}
}
