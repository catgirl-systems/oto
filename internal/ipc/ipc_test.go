package ipc

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/catgirl-systems/oto/internal/config"
	"github.com/catgirl-systems/oto/internal/daemon"
	"github.com/catgirl-systems/oto/internal/storage"
	storageDB "github.com/catgirl-systems/oto/internal/storage/db"
)

func TestStatusMethodsBodyAndSocketMode(t *testing.T) {
	c := config.Default()
	c.Soulseek.Username, c.Soulseek.Password = "u", "p"
	c.DownloadDir = t.TempDir()
	shareRoot := t.TempDir()
	must(t, os.Mkdir(filepath.Join(shareRoot, "Album"), 0700))
	must(t, os.WriteFile(filepath.Join(shareRoot, "Album", "song.flac"), []byte("audio"), 0600))
	c.Shares = []config.Share{{Name: "Music", Path: shareRoot}}
	journalPath := filepath.Join(t.TempDir(), "state.sqlite3")
	svc, err := daemon.New(c, journalPath)
	must(t, err)
	defer svc.Close()
	if _, err := svc.QueueDownloads([]daemon.DownloadRequest{{Username: "peer", Files: []daemon.DownloadItem{{Filename: "Album/song", Size: 4}}}}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "run", "slsk.sock")
	srv := NewServer(svc, path)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	var snap daemon.Snapshot
	cl := NewClient(path)
	for i := 0; i < 50; i++ {
		if err := cl.Do(context.Background(), "GET", "/v1/state", nil, &snap); err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if snap.Config.Soulseek.Username != "u" || snap.Presence != daemon.PresenceOffline {
		t.Fatalf("snapshot: %+v", snap)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("socket mode: %v %v", st, err)
	}
	if err := cl.SetPresence(context.Background(), daemon.PresenceOffline); err != nil {
		t.Fatalf("offline presence route: %v", err)
	}
	if _, err := cl.CheckListeningPort(context.Background()); err == nil || !strings.Contains(err.Error(), daemon.ErrNotStarted.Error()) {
		t.Fatalf("offline port check error: %v", err)
	}
	portResp, err := cl.http.Do(mustRequest(http.MethodPost, "http://oto.local/v1/network/port-check", nil))
	must(t, err)
	failIfFmt(t, portResp.StatusCode != http.StatusServiceUnavailable, "offline port check status %d", portResp.StatusCode)
	portResp.Body.Close()
	passwordResp, err := cl.http.Do(mustRequest("PUT", "http://oto.local/v1/account/password", strings.NewReader(`{"password":"   "}`)))
	must(t, err)
	failIfFmt(t, passwordResp.StatusCode != http.StatusBadRequest, "empty password status %d", passwordResp.StatusCode)
	passwordResp.Body.Close()
	result, err := cl.ChangePassword(context.Background(), "new-secret")
	failIfFmt(t, err == nil || result.Changed || strings.Contains(err.Error(), "new-secret"), "disconnected password route leaked or accepted the password: %+v %v", result, err)
	wish, err := cl.PutWishlist(context.Background(), "rare album", "type:audio")
	failIfFmt(t, err != nil || wish.ID == "" || wish.Filter != "type:audio", "put wishlist: %+v %v", wish, err)
	wishes, err := cl.Wishlist(context.Background())
	failIfFmt(t, err != nil || len(wishes) != 1 || wishes[0].ID != wish.ID, "list wishlist: %+v %v", wishes, err)
	if _, err := cl.OpenWishlist(context.Background(), wish.ID); err == nil || !strings.Contains(err.Error(), "no cached results") {
		t.Fatalf("open empty wishlist: %v", err)
	}
	if _, err := cl.RunWishlist(context.Background(), wish.ID); err == nil || !strings.Contains(err.Error(), daemon.ErrNotStarted.Error()) {
		t.Fatalf("offline wishlist run: %v", err)
	}
	if err := cl.RemoveWishlist(context.Background(), wish.ID); err != nil {
		t.Fatalf("remove wishlist: %v", err)
	}
	if err := cl.TransferAction(context.Background(), "d-1", "cancel"); err != nil || svc.Downloads()[0].State != "cancelled" {
		t.Fatalf("cancel transfer route: %v %+v", err, svc.Downloads())
	}
	if _, err := cl.Rescan(context.Background()); err != nil {
		t.Fatalf("rescan shares route: %v", err)
	}
	shareEntries, err := cl.BrowseShares(context.Background(), "Music")
	failIfFmt(t, err != nil || len(shareEntries) != 1 || shareEntries[0].Name != "Album" || !shareEntries[0].Directory, "browse share root: %+v %v", shareEntries, err)
	shareEntries, err = cl.BrowseShares(context.Background(), "Music/Album")
	failIfFmt(t, err != nil || len(shareEntries) != 1 || shareEntries[0].Name != "song.flac", "browse nested share: %+v %v", shareEntries, err)
	state, err := storage.Open(journalPath)
	must(t, err)
	ctx = context.Background()
	snapshotID, err := state.Queries().CreateShareSnapshot(ctx, storageDB.CreateShareSnapshotParams{Source: "remote", NormalizedUsername: "peer", CreatedAt: time.Now().UnixMilli()})
	if err == nil {
		_, err = state.SQL().Exec("UPDATE share_snapshots SET state = 'published' WHERE id = ?", snapshotID)
	}
	if err == nil {
		err = state.Queries().InsertShareEntry(ctx, storageDB.InsertShareEntryParams{SnapshotID: snapshotID, Ordinal: 0, Kind: "remote", Path: `Music\cached.flac`, Size: storage.EncodeUint64(42)})
	}
	if err == nil {
		err = state.Queries().SetShareHead(ctx, storageDB.SetShareHeadParams{Source: "remote", NormalizedUsername: "peer", SnapshotID: snapshotID})
	}
	if closeErr := state.Close(); err == nil {
		err = closeErr
	}
	must(t, err)
	savedBrowses, err := cl.SavedBrowses(context.Background())
	failIfFmt(t, err != nil || len(savedBrowses) != 1 || savedBrowses[0].Username != "peer", "saved browse list: %+v %v", savedBrowses, err)
	browse, err := cl.Browse(context.Background(), "peer")
	failIfFmt(t, err != nil || !browse.Cached || browse.Revision == 0 || len(browse.Entries) != 1 || browse.Entries[0].Name != `Music` || browse.TotalEntries != 2, "cached browse route: %+v %v", browse, err)
	page, err := cl.BrowsePage(context.Background(), daemon.BrowsePageRequest{Username: "peer", Revision: browse.Revision, Folder: "Music"})
	failIfFmt(t, err != nil || len(page.Entries) != 1 || page.Entries[0].Name != `Music\cached.flac`, "browse page route: %+v %v", page, err)
	rename := daemon.BrowseDownloadRequest{Username: "peer", Revision: browse.Revision, Selection: map[int]bool{page.Entries[0].ID: true}, Destination: "peer/Music/renamed.flac"}
	queuedAs, err := cl.QueueBrowse(ctx, rename)
	failIfFmt(t, err != nil || queuedAs.Queued != 1, "download-as route: %+v %v", queuedAs, err)
	if got := svc.Downloads()[1]; got.Filename != `Music\cached.flac` || got.Destination != rename.Destination {
		t.Fatalf("download-as changed remote filename: %+v", got)
	}
	rename.Destination = ""
	if err := cl.Do(ctx, http.MethodPost, "/v1/browse/download-as", rename, nil); err == nil || len(svc.Downloads()) != 2 {
		t.Fatal("download-as accepted an empty destination")
	}
	folderRename := daemon.FolderDownloadRequest{Username: "peer", Folder: "Music", Destination: "peer/Renamed", DownloadDir: t.TempDir(), Files: []daemon.DownloadItem{{Filename: `Music\cached.flac`, Size: 42}}}
	if queued, err := cl.QueueFolder(ctx, folderRename); err != nil || queued != 1 {
		t.Fatalf("folder download-as route: queued=%d %v", queued, err)
	}
	if got := svc.Downloads()[2]; got.Destination != "peer/Renamed/cached.flac" || got.Filename != `Music\cached.flac` {
		t.Fatalf("folder download-as destination: %+v", got)
	}
	folderRename.Destination = ""
	if err := cl.Do(ctx, http.MethodPost, "/v1/folder-downloads/as", folderRename, nil); err == nil {
		t.Fatal("folder download-as accepted an empty destination")
	}
	pagedFolder := daemon.BrowseDownloadRequest{Username: "peer", Folder: "Music", Destination: "peer/Renamed", Revision: browse.Revision, DownloadDir: t.TempDir(), Recursive: true}
	if queued, err := cl.QueueBrowse(ctx, pagedFolder); err != nil || queued.Queued != 1 {
		t.Fatalf("paged folder download-as route: %+v %v", queued, err)
	}
	if got := svc.Downloads()[3]; got.Destination != "peer/Renamed/cached.flac" || got.Filename != `Music\cached.flac` {
		t.Fatalf("paged folder download-as destination: %+v", got)
	}
	if _, err := cl.SaveBrowse(context.Background(), "peer", browse.Revision); err != nil {
		t.Fatalf("save browse route: %v", err)
	}
	resp, err := cl.http.Do(mustRequest("POST", "http://oto.local/v1/search", strings.NewReader(`{"query":"song","filter":"wat:true"}`)))
	must(t, err)
	failIfFmt(t, resp.StatusCode != http.StatusBadRequest, "invalid initial filter status %d", resp.StatusCode)
	resp.Body.Close()
	resp, err = cl.http.Do(mustRequest("GET", "http://oto.local/v1/searches?id=missing&filter=size:nope", nil))
	must(t, err)
	failIfFmt(t, resp.StatusCode != http.StatusBadRequest, "invalid page filter status %d", resp.StatusCode)
	resp.Body.Close()
	resp, err = cl.http.Do(mustRequest("GET", "http://oto.local/v1/searches?id=missing", nil))
	must(t, err)
	failIfFmt(t, resp.StatusCode != http.StatusNotFound, "missing search status %d", resp.StatusCode)
	resp.Body.Close()
	resp, err = cl.http.Do(mustRequest("POST", "http://oto.local/v1/folder-downloads", strings.NewReader(`{}`)))
	must(t, err)
	failIfFmt(t, resp.StatusCode != http.StatusBadRequest, "invalid folder download status %d", resp.StatusCode)
	resp.Body.Close()
	big := strings.Repeat("x", int(MaxBodySize)+1)
	resp, err = cl.http.Do(mustRequest("POST", "http://oto.local/v1/downloads", strings.NewReader(big)))
	must(t, err)
	failIfFmt(t, resp.StatusCode != http.StatusRequestEntityTooLarge, "body status %d", resp.StatusCode)
	resp.Body.Close()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("server did not stop")
	}
}
func mustRequest(method, path string, body io.Reader) *http.Request {
	r, _ := http.NewRequest(method, path, body)
	return r
}
func TestStaleSocketIsRemovedAfterFailedDial(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, "slsk.sock")
	must(t, os.WriteFile(p, []byte("stale"), 0600))
	c := config.Default()
	c.Soulseek.Username, c.Soulseek.Password = "u", "p"
	c.DownloadDir = t.TempDir()
	svc, _ := daemon.New(c, filepath.Join(d, "j"))
	defer svc.Close()
	srv := NewServer(svc, p)
	ln, err := srv.Listen()
	must(t, err)
	ln.Close()
	os.Remove(p)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return fn(request) }

func TestBrowseClientAcceptsLargeShareLists(t *testing.T) {
	name := strings.Repeat("x", int(MaxBodySize)+1024)
	payload := `{"entries":[{"Name":"` + name + `"}],"revision":1}`
	client := &Client{http: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(payload)), Header: make(http.Header)}, nil
	})}}
	result, err := client.Browse(context.Background(), "peer")
	failIfFmt(t, err != nil || len(result.Entries) != 1 || result.Entries[0].Name != name, "large browse response: entries=%d err=%v", len(result.Entries), err)
}
