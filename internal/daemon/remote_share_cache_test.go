package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/catgirl-systems/oto/internal/soulseek"
)

func remoteShareService(t *testing.T) *Service {
	t.Helper()
	dir := t.TempDir()
	service, err := New(testConfig(t), filepath.Join(dir, "state.sqlite3"))
	must(t, err)
	t.Cleanup(func() { _ = service.Close() })
	return service
}

func TestBrowseProgressIgnoresStaleOperations(t *testing.T) {
	service := remoteShareService(t)
	firstKey, firstGeneration, firstUpdate := service.beginBrowseProgress("peer", 0)
	if progress := service.BrowseProgress("peer"); progress == nil || progress.Username != "peer" {
		t.Fatalf("initial progress: %+v", progress)
	}
	firstUpdate(25, 100)
	secondKey, secondGeneration, secondUpdate := service.beginBrowseProgress("peer", 0)
	firstUpdate(100, 100)
	service.finishBrowseProgress(firstKey, firstGeneration, false)
	if progress := service.BrowseProgress("peer"); progress == nil || progress.Received != 0 {
		t.Fatalf("stale operation changed replacement: %+v", progress)
	}
	secondUpdate(200, 200)
	service.finishBrowseProgress(secondKey, secondGeneration, true)
	if progress := service.BrowseProgress("peer"); progress == nil || progress.Received != 200 {
		t.Fatalf("completed progress: %+v", progress)
	}
}

func TestRemoteShareCacheRoundTripPreservesOrderAndDuplicates(t *testing.T) {
	service := remoteShareService(t)
	entries := []soulseek.ShareEntry{
		{Name: `Music`, Directory: true, Private: true},
		{Name: `Music\song.flac`, Size: ^uint64(0), Private: true, Extension: "flac", Bitrate: 320, Duration: 125, VBR: true, VBRKnown: true, SampleRate: 44100, BitDepth: 24},
		{Name: `Music\song.flac`, Size: 42, Extension: "flac"},
	}
	service.client = &soulseek.Client{}
	service.fullBrowse = func(context.Context, *soulseek.Client, string, func(uint64, uint64)) ([]soulseek.ShareEntry, error) {
		return entries, nil
	}
	live, err := service.BrowseComplete(context.Background(), "Alice")
	failIfFmt(t, err != nil || live.Cached || !reflect.DeepEqual(live.Entries, entries), "live browse: %+v %v", live, err)
	saved, err := service.SaveBrowse("Alice", live.Revision)
	failIfFmt(t, err != nil || saved.Username != "Alice" || saved.SavedAt.IsZero(), "save browse: %+v %v", saved, err)
	browses, err := service.SavedBrowses()
	failIfFmt(t, err != nil || len(browses) != 1 || browses[0].Username != "Alice" || !browses[0].SavedAt.Equal(saved.SavedAt), "saved browses: %+v %v", browses, err)
	path := service.journalPath
	must(t, service.Close())
	fresh, err := New(testConfig(t), path)
	must(t, err)
	defer fresh.Close()
	cached, err := fresh.BrowseComplete(context.Background(), "aLiCe")
	failIfFmt(t, err != nil || !cached.Cached || !cached.SavedAt.Equal(saved.SavedAt) || !reflect.DeepEqual(cached.Entries, entries), "cached browse: %+v %v", cached, err)
}

func TestRemoteShareCacheFallbackAndStaleRevision(t *testing.T) {
	service := remoteShareService(t)
	oldEntries := []soulseek.ShareEntry{{Name: `Old\song.mp3`, Size: 1}}
	old, err := service.rememberBrowse(context.Background(), "peer", oldEntries, false, time.Time{}, 0)
	must(t, err)
	if _, err := service.SaveBrowse("peer", old.Revision); err != nil {
		t.Fatal(err)
	}
	service.client = &soulseek.Client{}
	remoteErr := errors.New("peer unavailable")
	service.fullBrowse = func(context.Context, *soulseek.Client, string, func(uint64, uint64)) ([]soulseek.ShareEntry, error) {
		return nil, remoteErr
	}
	fallback, err := service.BrowseComplete(context.Background(), "peer")
	failIfFmt(t, err != nil || !fallback.Cached || !reflect.DeepEqual(fallback.Entries, oldEntries), "fallback: %+v %v", fallback, err)
	newEntries := []soulseek.ShareEntry{{Name: `New\song.mp3`, Size: 2}}
	service.fullBrowse = func(context.Context, *soulseek.Client, string, func(uint64, uint64)) ([]soulseek.ShareEntry, error) {
		return newEntries, nil
	}
	live, err := service.BrowseComplete(context.Background(), "peer")
	failIfFmt(t, err != nil || live.Cached || !reflect.DeepEqual(live.Entries, newEntries), "refresh: %+v %v", live, err)
	if _, err := service.SaveBrowse("peer", fallback.Revision); !errors.Is(err, ErrBrowseRevision) {
		t.Fatalf("stale revision accepted: %v", err)
	}
	if _, err := service.SaveBrowse("peer", live.Revision); err != nil {
		t.Fatal(err)
	}
}
