package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/catgirl-systems/oto/internal/config"
	"github.com/catgirl-systems/oto/internal/soulseek"
)

func safeSegment(value string) string {
	value = strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("-_.", r) {
			return r
		}
		return '_'
	}, value)
	if value == "" || value == "." || value == ".." {
		return "peer"
	}
	return value
}

func incompletePath(id string) string {
	return filepath.Join(config.DataDir(), "incomplete", id+".part")
}

func (s *Service) startDownload(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.requeueDownloads || s.ctx == nil || s.ctx.Err() != nil || s.downloadCancels[id] != nil {
		return
	}
	if i := s.downloadIndexLocked(id); i >= 0 {
		download := s.journal.Downloads[i]
		if download.State != "queued" && download.State != "incomplete" &&
			!(download.State == "retrying" && !download.RetryAt.After(time.Now())) {
			return
		}
		s.prepareTransferLocked(id)
		ctx, cancel := context.WithCancel(s.ctx)
		done := make(chan struct{})
		s.downloadCancels[id], s.downloadDone[id] = cancel, done
		slots := s.downloadSlots
		s.downloadWG.Add(1)
		go func() {
			defer s.downloadWG.Done()
			defer func() {
				cancel()
				s.mu.Lock()
				delete(s.downloadCancels, id)
				delete(s.downloadDone, id)
				offer := s.receivedOffers[id]
				delete(s.receivedOffers, id)
				delete(s.receivedAddresses, id)
				close(done)
				s.mu.Unlock()
				if offer != nil {
					offer.Reject()
				}
			}()
			s.runDownload(ctx, download, slots)
		}()
		return
	}
}

func (s *Service) resumeDownloads() {
	s.mu.Lock()
	var ids []string
	for i := range s.journal.Downloads {
		if state := s.journal.Downloads[i].State; state == "queued" || state == "incomplete" || state == "running" || state == "finalizing" {
			ids = append(ids, s.journal.Downloads[i].ID)
		}
	}
	starts := make([]string, 0, len(ids))
	for _, id := range ids {
		i := s.downloadIndexLocked(id)
		if i < 0 {
			continue
		}
		previous := s.snapshotLocked(id)
		s.journal.Downloads[i].State = "queued"
		s.journal.Downloads[i].UpdatedAt = time.Now().UTC()
		if err := s.persistDownloadLocked(s.journal.Downloads[i]); err != nil {
			s.restoreLocked(previous)
			s.event(slog.LevelWarn, "download_resume_persist_failed", err)
		} else {
			starts = append(starts, id)
		}
	}
	s.mu.Unlock()
	for _, id := range starts {
		s.startDownload(id)
	}
}

func (s *Service) downloadPeerSlot(username string) chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	peerSlot := s.downloadPeers[username]
	if peerSlot == nil {
		peerSlot = make(chan struct{}, 1)
		s.downloadPeers[username] = peerSlot
	}
	return peerSlot
}

func (s *Service) runDownload(ctx context.Context, download Download, slots chan struct{}) {
	id := download.ID
	peerSlot := s.downloadPeerSlot(download.Username)
	select {
	case peerSlot <- struct{}{}:
		defer func() { <-peerSlot }()
	case <-ctx.Done():
		return
	}
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-ctx.Done():
		return
	}
	if ctx.Err() != nil {
		return
	}
	s.mu.RLock()
	offer := s.receivedOffers[id]
	s.mu.RUnlock()
	if receivedDownload(download) {
		s.mu.RLock()
		allowed := s.receivingConsentLocked(download.StatsAccount, download.Username)
		s.mu.RUnlock()
		if !allowed {
			s.finishDownload(id, "failed", download.Offset, ErrReceivingDenied)
			return
		}
	}
	downloadRoot := download.DownloadDir
	if downloadRoot == "" {
		s.mu.RLock()
		downloadRoot = s.cfg.DownloadDir
		s.mu.RUnlock()
	}
	partPath := incompletePath(id)
	if err := os.MkdirAll(filepath.Dir(partPath), 0700); err != nil {
		s.finishDownload(id, "failed", download.Offset, err)
		return
	}
	file, err := os.OpenFile(partPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		s.finishDownload(id, "failed", download.Offset, err)
		return
	}
	offset := download.Offset
	defer func() {
		if ctx.Err() != nil {
			if stat, err := file.Stat(); err == nil && stat.Size() >= 0 {
				offset = uint64(stat.Size())
			}
			// Explicit pause/cancel takes precedence over shutdown requeueing.
			s.updateDownload(id, "queued", offset, nil)
		}
		_ = file.Close()
	}()
	stat, err := file.Stat()
	if err != nil || stat.Size() < 0 || uint64(stat.Size()) > download.Size {
		if err == nil {
			err = errors.New("partial file exceeds expected size")
		}
		s.finishDownload(id, "failed", offset, err)
		return
	}
	offset = uint64(stat.Size())
	if err := s.updateDownload(id, "running", offset, nil); err != nil {
		return
	}

	// A previous attempt may have downloaded everything but failed to move it.
	if offset < download.Size || offer != nil {
		client, err := s.waitClient(ctx)
		if err == nil {
			s.mu.Lock()
			identity := s.cfg
			identity.Soulseek.Server, identity.Soulseek.Username = client.AccountIdentity()
			account := accountKey(identity)
			if receivedDownload(download) && account != download.StatsAccount {
				s.mu.Unlock()
				s.finishDownload(id, "failed", offset, ErrReceivingDenied)
				return
			}
			var accountErr error
			if i := s.downloadIndexLocked(id); i >= 0 {
				previous := s.snapshotLocked(id)
				s.journal.Downloads[i].StatsAccount = account
				s.statsBeginLocked(id, account)
				accountErr = s.persistDownloadLocked(s.journal.Downloads[i])
				if accountErr != nil {
					s.restoreLocked(previous)
				}
			}
			s.mu.Unlock()
			if accountErr != nil {
				return
			}
			ctx = s.transferContext(ctx, id, download.Username)
			s.event(slog.LevelInfo, "download_attempt_started", nil, slog.String("transfer_id", id), slog.String("peer_username", download.Username), slog.Uint64("offset", offset))
			progress := func(progress soulseek.Progress) { s.updateTransferProgress(id, progress) }
			start := func() { s.startTransfer(id, offset) }
			dst := partFile{file, func(size uint64) error {
				if err := file.Truncate(0); err != nil {
					return err
				}
				offset = 0
				return s.resizeDownload(id, size)
			}}
			if receivedDownload(download) {
				authorize := s.receivingAuthorization(ctx, client, download)
				if offer != nil {
					err = client.ReceiveOfferedFileWithAuthorization(ctx, offer, offset, dst, progress, start, authorize)
				} else {
					err = client.DownloadWithAuthorization(ctx, download.Username, download.Filename, download.Size, offset, dst, progress, start, authorize)
				}
			} else {
				err = client.DownloadWithStart(ctx, download.Username, download.Filename, download.Size, offset, dst, progress, start)
			}
			s.mu.Lock()
			s.stopTransferLocked(id)
			s.mu.Unlock()
		}
		if current, statErr := file.Stat(); statErr == nil && current.Size() >= 0 {
			offset = uint64(current.Size())
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			s.finishDownload(id, "failed", offset, err)
			return
		}
	}
	if err := file.Sync(); err != nil {
		s.finishDownload(id, "failed", offset, err)
		return
	}
	if err := file.Close(); err != nil {
		s.finishDownload(id, "failed", offset, err)
		return
	}
	if ctx.Err() == nil {
		s.completeDownloadContext(ctx, id, downloadRoot, partPath)
	}
}

// partFile starts over when the peer's file no longer has the queued size
type partFile struct {
	*os.File
	resize func(uint64) error
}

func (p partFile) Resize(size uint64) error { return p.resize(size) }

func (s *Service) resizeDownload(id string, size uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.downloadIndexLocked(id)
	if i < 0 {
		return os.ErrNotExist
	}
	d := &s.journal.Downloads[i]
	d.Size, d.Offset = size, 0
	if transfer := s.transfers[id]; transfer.ID != "" {
		transfer.Total, transfer.Done = size, 0
		s.transfers[id] = transfer
	}
	return s.persistDownloadLocked(*d)
}

func (s *Service) waitClient(ctx context.Context) (*soulseek.Client, error) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		s.mu.RLock()
		client := s.client
		s.mu.RUnlock()
		if client != nil {
			return client, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (s *Service) downloadByID(id string) (Download, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if i := s.downloadIndexLocked(id); i >= 0 {
		return s.journal.Downloads[i], true
	}
	return Download{}, false
}

func (s *Service) updateTransferProgress(id string, progress soulseek.Progress) {
	state := progress.State
	if state == "" {
		state = "running"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statsProgressLocked(id, progress.Done)
	if transfer := s.transfers[id]; transfer.ID != "" && (transfer.State == "running" || transfer.State == "queued") {
		if state == "queued" && s.transferTiming[id].streamBegan {
			return
		}
		transfer.Done, transfer.Total, transfer.State, transfer.Queue = progress.Done, progress.Total, state, progress.Queue
		s.transfers[id] = transfer
		if i := s.downloadIndexLocked(id); i >= 0 {
			s.journal.Downloads[i].Offset = progress.Done
			s.journal.Downloads[i].UpdatedAt = time.Now().UTC()
			if s.telemetry != nil {
				s.telemetry.dirtyDownloads[id] = true
			}
		}
		s.progressTransferLocked(id, progress.Done)
	}
}

func (s *Service) updateDownload(id, state string, offset uint64, failure error) error {
	var actualState, peer string
	var retryAt time.Time
	var attempt uint64
	logFailure := failure
	defer func() {
		if actualState == "" {
			return
		}
		level := slog.LevelInfo
		if actualState == "retrying" {
			level = slog.LevelWarn
		}
		if actualState == "failed" || actualState == "persist_failed" {
			level = slog.LevelError
		}
		s.event(level, "download_state", logFailure, slog.String("transfer_id", id), slog.Uint64("attempt_id", attempt), slog.String("peer_username", peer), slog.String("state", actualState), slog.Time("retry_at", retryAt), slog.Uint64("offset", offset))
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := s.downloadIndexLocked(id); i >= 0 && s.journal.Downloads[i].State != "completed" {
		d := &s.journal.Downloads[i]
		previous := s.snapshotLocked(id)
		peer = d.Username
		if s.telemetry != nil {
			if a := s.telemetry.attempts[id]; a != nil {
				attempt = a.event.Attempt
			}
		}
		if d.State == "paused" || d.State == "cancelled" {
			state, failure = d.State, nil
		}
		if state == "running" && s.telemetry != nil {
			if s.telemetry.queued == nil {
				s.telemetry.queued = map[string]time.Time{}
			}
			s.telemetry.queued[id] = d.UpdatedAt
		}
		d.State, d.Offset, d.Error, d.UpdatedAt = state, offset, errString(failure), time.Now().UTC()
		d.RetryAt = time.Time{}
		if state == "failed" {
			if delay := downloadRetryDelay(failure); delay > 0 {
				d.State, d.RetryAt = "retrying", d.UpdatedAt.Add(delay)
				s.wakeRetries()
			}
		}
		actualState, retryAt, logFailure = d.State, d.RetryAt, failure
		if transfer := s.transfers[id]; transfer.ID != "" {
			transfer.State, transfer.Done, transfer.Error, transfer.Queue = d.State, d.Offset, d.Error, 0
			s.transfers[id] = transfer
			if state != "running" {
				s.stopTransferLocked(id)
			}
		}
		s.statsStateLocked(id, state)
		if err := s.persistDownloadLocked(*d); err != nil {
			if state == "running" {
				s.restoreLocked(previous)
			}
			// Worker outcomes cannot be undone; retain their dirty row and
			// accounting for the next checkpoint instead of losing the result.
			if s.telemetry != nil {
				s.telemetry.warning = "Persistence: " + err.Error()
			}
			actualState, logFailure = "persist_failed", err
			return err
		}
		return nil
	}
	return os.ErrNotExist
}

func (s *Service) finishDownload(id, state string, offset uint64, failure error) {
	_ = s.updateDownload(id, state, offset, failure)
}

func (s *Service) finalizePart(downloadRoot, partPath, relative, id string) (string, error) {
	target, err := soulseek.SafeJoin(downloadRoot, relative)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return "", err
	}
	target = unusedName(target)
	if err := os.Rename(partPath, target); err == nil {
		return target, nil
	} else if !errors.Is(err, syscall.EXDEV) {
		return "", err
	}
	temp := target + ".part-" + id
	source, err := os.Open(partPath)
	if err != nil {
		return "", err
	}
	defer source.Close()
	destination, err := os.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	_, copyErr := io.Copy(destination, source)
	if syncErr := destination.Sync(); copyErr == nil {
		copyErr = syncErr
	}
	if closeErr := destination.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		_ = os.Remove(temp)
		return "", copyErr
	}
	if err := os.Rename(temp, target); err != nil {
		_ = os.Remove(temp)
		return "", err
	}
	_ = os.Remove(partPath)
	return target, nil
}

func unusedName(path string) string {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return path
	}
	ext := filepath.Ext(path)
	base := strings.TrimSuffix(path, ext)
	for n := 1; ; n++ {
		candidate := fmt.Sprintf("%s (%d)%s", base, n, ext)
		if _, err := os.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate
		}
	}
}
