package soulseek

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"testing/synctest"
	"time"
)

type blockingDownloadWriter struct {
	started chan struct{}
	release chan struct{}
}

func (w *blockingDownloadWriter) WriteAt(p []byte, _ int64) (int, error) {
	close(w.started)
	<-w.release
	return len(p), nil
}

func TestDownloadCancellationWaitsForWriter(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer listener.Close()
	client := NewClient(ClientConfig{})
	defer client.Close()
	address := listener.Addr().(*net.TCPAddr)
	lookup := &peerAddressLookup{done: make(chan struct{}), address: PeerAddress{Username: "peer", IP: "127.0.0.1", Port: uint32(address.Port)}}
	close(lookup.done)
	client.addresses["peer"] = lookup
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	writer := &blockingDownloadWriter{started: make(chan struct{}), release: make(chan struct{})}
	defer func() {
		select {
		case <-writer.release:
		default:
			close(writer.release)
		}
	}()
	result := make(chan error, 1)
	go func() { result <- client.Download(ctx, "peer", "song", 4, 0, writer, nil) }()
	_ = listener.(*net.TCPListener).SetDeadline(time.Now().Add(time.Second))
	peer, err := listener.Accept()
	must(t, err)
	defer peer.Close()
	_ = peer.SetDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := ReadInitFrame(peer); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadFrame(peer); err != nil {
		t.Fatal(err)
	}
	must(t, writeMessage(peer, TransferRequest{Direction: 1, Token: 7, Filename: "song", Size: 4}))
	if _, _, err := ReadFrame(peer); err != nil {
		t.Fatal(err)
	}
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	_ = right.SetDeadline(time.Now().Add(2 * time.Second))
	go client.serveFile(left)
	var token [4]byte
	binary.LittleEndian.PutUint32(token[:], 7)
	if _, err := right.Write(token[:]); err != nil {
		t.Fatal(err)
	}
	var offset [8]byte
	if _, err := io.ReadFull(right, offset[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := right.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-writer.started:
	case <-ctx.Done():
		t.Fatal("file writer did not start")
	}
	_ = peer.Close() // Losing the control connection must not own the file writer.
	cancel()
	select {
	case err := <-result:
		t.Fatalf("Download returned before its writer stopped: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(writer.release)
	select {
	case err := <-result:
		failIfFmt(t, !errors.Is(err, context.Canceled), "cancel result: %v", err)
	case <-time.After(time.Second):
		t.Fatal("Download failed to release stopped writer")
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	failIf(t, len(client.requested) != 0 || len(client.downloads) != 0, "cancelled download left pending requests")
}

func TestDownloadControlConnectionLifetime(t *testing.T) {
	for _, action := range []string{"complete", "resume", "late_file", "short_file", "rejected", "before_accept", "separate_rejection", "separate_failure", "separate_size_change", "disk_failure"} {
		t.Run(action, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			must(t, err)
			defer listener.Close()
			_ = listener.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
			manager := protocolDiagnostics(t, func(records []map[string]any) { checkDownloadEvents(t, action, records) })
			logger := manager.Logger().With("transfer_id", "d-test", "attempt_id", 2)
			client := NewClient(ClientConfig{Logger: logger})
			defer client.Close()
			lookup := &peerAddressLookup{done: make(chan struct{}), address: PeerAddress{IP: "127.0.0.1", Port: uint32(listener.Addr().(*net.TCPAddr).Port)}}
			close(lookup.done)
			client.addresses["peer"] = lookup
			file, err := os.CreateTemp(t.TempDir(), "partial")
			must(t, err)
			defer file.Close()
			if action == "disk_failure" {
				file.Close()
			}
			var prefix []byte
			if action == "resume" {
				prefix = []byte("pre")
				_, err := file.WriteAt(prefix, 0)
				must(t, err)
			}
			chunk := bytes.Repeat([]byte("a"), 32<<10)
			contents := append(append(append([]byte(nil), prefix...), chunk...), []byte("tail")...)
			progress := make(chan Progress, 2)
			result := make(chan error, 1)
			go func() {
				result <- client.Download(ctx, "peer", "song", uint64(len(contents)), uint64(len(prefix)), file, func(p Progress) { progress <- p })
			}()
			peer, err := listener.Accept()
			must(t, err)
			defer peer.Close()
			_ = peer.SetDeadline(time.Now().Add(5 * time.Second))
			if _, _, err := ReadInitFrame(peer); err != nil {
				t.Fatal(err)
			}
			if command, _, err := ReadFrame(peer); err != nil || command != PeerQueueUpload {
				t.Fatalf("queue request: %d %v", command, err)
			}
			if wait := client.DownloadWaitSeconds("peer", "song", time.Now().Add(time.Minute)); wait != nil {
				t.Fatal("setup advertised a file-data wait")
			}
			if action == "before_accept" {
				_ = peer.Close()
				if err := <-result; !errors.Is(err, io.EOF) {
					t.Fatalf("unaccepted download lost transport error: %v", err)
				}
				return
			}
			control := peer
			separate := action == "separate_rejection" || action == "separate_failure" || action == "separate_size_change"
			if separate {
				incoming, remote := net.Pipe()
				defer incoming.Close()
				defer remote.Close()
				_ = remote.SetDeadline(time.Now().Add(5 * time.Second))
				go client.serveMessagePeer(incoming, PeerInitMessage{Username: "peer", Type: "P"})
				control = remote
			}
			request := TransferRequest{Direction: 1, Token: 7, Filename: "song", Size: uint64(len(contents))}
			if action == "separate_size_change" {
				request.Size++
			}
			must(t, writeMessage(control, request))
			if action == "separate_size_change" {
				if err := <-result; err == nil || err.Error() != "soulseek: remote file size changed" {
					t.Fatalf("lost incoming setup failure: %v", err)
				}
				return
			}
			if command, _, err := ReadFrame(control); err != nil || command != PeerTransferResponse {
				t.Fatalf("transfer response: %d %v", command, err)
			}
			if action == "late_file" {
				_ = peer.Close()
				select {
				case err := <-result:
					t.Fatalf("control close cancelled accepted setup: %v", err)
				case <-time.After(20 * time.Millisecond):
				}
			}
			left, right := net.Pipe()
			defer left.Close()
			defer right.Close()
			_ = right.SetDeadline(time.Now().Add(5 * time.Second))
			go client.serveFile(left)
			must(t, binary.Write(right, binary.LittleEndian, uint32(7)))
			var offset uint64
			if err := binary.Read(right, binary.LittleEndian, &offset); err != nil || offset != uint64(len(prefix)) {
				t.Fatalf("resume offset: %d %v", offset, err)
			}
			if _, err := right.Write(chunk); err != nil {
				t.Fatal(err)
			}
			if action == "disk_failure" {
				if err := <-result; !errors.Is(err, os.ErrClosed) {
					t.Fatalf("lost disk failure: %v", err)
				}
				return
			}
			select {
			case <-progress:
			case <-ctx.Done():
				t.Fatal("file transfer never started")
			}
			if separate {
				_ = peer.Close()
				select {
				case err := <-result:
					t.Fatalf("original control close cancelled incoming transfer: %v", err)
				case <-time.After(20 * time.Millisecond):
				}
			}
			if action == "separate_failure" {
				must(t, writeMessage(control, QueueFailedMessage{Filename: "song"}))
				if err := <-result; !errors.Is(err, ErrUploadFailed) {
					t.Fatalf("lost incoming upload failure: %v", err)
				}
				return
			}
			if action == "rejected" || action == "separate_rejection" {
				must(t, writeMessage(control, QueueDenied{Filename: "song", Reason: "File not shared"}))
				var rejected *DownloadRejectedError
				if err := <-result; !errors.As(err, &rejected) || rejected.Reason != "File not shared" {
					t.Fatalf("lost explicit rejection: %v", err)
				}
				return
			}
			_ = peer.Close()
			select {
			case err := <-result:
				t.Fatalf("control close cancelled active file: %v", err)
			case <-time.After(20 * time.Millisecond):
			}
			// Inspect the actual blocked file reader without waiting 42 real seconds.
			// A control close must not erase the observation.
			for {
				wait := client.DownloadWaitSeconds("peer", "song", time.Now().Add(42*time.Second))
				if wait != nil && *wait >= 42 {
					break
				}
				failIf(t, ctx.Err() != nil, "active file never exposed its data wait")
				time.Sleep(time.Millisecond)
			}
			tail := []byte("tail")
			if action == "short_file" {
				tail = tail[:2]
				contents = contents[:len(contents)-2]
			}
			if _, err := right.Write(tail); err != nil {
				t.Fatal(err)
			}
			_ = right.Close()
			err = <-result
			if action == "short_file" {
				failIfFmt(t, !errors.Is(err, io.ErrUnexpectedEOF), "short file lost retryable error: %v", err)
			} else if err != nil {
				t.Fatalf("download failed: %v", err)
			}
			if wait := client.DownloadWaitSeconds("peer", "song", time.Now().Add(time.Minute)); wait != nil {
				t.Fatal("finished download retained its wait")
			}
			if got, err := os.ReadFile(file.Name()); err != nil || !bytes.Equal(got, contents) {
				t.Fatalf("downloaded data mismatch: got %d bytes, want %d: %v", len(got), len(contents), err)
			}
		})
	}
}

func TestDownloadFileSetupDeadline(t *testing.T) {
	for _, phase := range []string{"missing_file", "active_file", "stalled_offset"} {
		synctest.Test(t, func(t *testing.T) {
			client := NewClient(ClientConfig{})
			defer client.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			file, err := os.CreateTemp(t.TempDir(), "partial")
			must(t, err)
			defer file.Close()
			pending := &pendingDownload{size: 4, writer: file, done: make(chan error, 1), ctx: ctx}
			peer, remote := net.Pipe()
			defer peer.Close()
			defer remote.Close()
			go func() { _, _, _ = ReadFrame(remote) }()
			must(t, client.acceptDownload(peer, pending, TransferRequest{Token: 7, Size: 4}))
			collision := &pendingDownload{size: 4, done: make(chan error, 1), ctx: ctx}
			if err := client.acceptDownload(peer, collision, TransferRequest{Token: 7, Size: 4}); err == nil {
				t.Fatal("accepted a duplicate file connection token")
			}
			if phase == "missing_file" {
				if err := <-pending.done; !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("missing setup timeout: %v", err)
				}
				client.mu.Lock()
				defer client.mu.Unlock()
				failIf(t, len(client.downloads) != 0, "expired file token remains registered")
				return
			}
			left, right := net.Pipe()
			defer left.Close()
			defer right.Close()
			go client.serveFile(left)
			must(t, binary.Write(right, binary.LittleEndian, uint32(7)))
			if phase == "stalled_offset" {
				if err := <-pending.done; !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("offset handshake did not time out: %v", err)
				}
				return
			}
			var offset uint64
			must(t, binary.Read(right, binary.LittleEndian, &offset))
			time.Sleep(2 * time.Minute) // Virtual time: setup deadlines must not cap a live transfer.
			select {
			case err := <-pending.done:
				t.Fatalf("setup timeout affected active file: %v", err)
			default:
			}
			if _, err := right.Write([]byte("data")); err != nil {
				t.Fatal(err)
			}
			must(t, <-pending.done)
		})
	}
}

type resizableFile struct {
	*os.File
	resized *uint64
}

func (f resizableFile) Resize(size uint64) error {
	*f.resized = size
	return f.Truncate(0)
}

func TestDownloadFollowsPeerReportedSize(t *testing.T) {
	// reported is the size in the peer's transfer request; 0 is old SoulseekQt above 2 GB
	for name, reported := range map[string]uint64{"changed": 4, "zero": 0} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			must(t, err)
			defer listener.Close()
			client := NewClient(ClientConfig{})
			defer client.Close()
			lookup := &peerAddressLookup{done: make(chan struct{}), address: PeerAddress{IP: "127.0.0.1", Port: uint32(listener.Addr().(*net.TCPAddr).Port)}}
			close(lookup.done)
			client.addresses["peer"] = lookup
			file, err := os.CreateTemp(t.TempDir(), "partial")
			must(t, err)
			defer file.Close()
			_, err = file.WriteAt([]byte("stale"), 0)
			must(t, err)
			var resized uint64
			result := make(chan error, 1)
			go func() {
				result <- client.Download(ctx, "peer", "song", 8, 5, resizableFile{file, &resized}, nil)
			}()
			peer, err := listener.Accept()
			must(t, err)
			defer peer.Close()
			_ = peer.SetDeadline(time.Now().Add(5 * time.Second))
			_, _, err = ReadInitFrame(peer)
			must(t, err)
			_, _, err = ReadFrame(peer)
			must(t, err)
			must(t, writeMessage(peer, TransferRequest{Direction: 1, Token: 7, Filename: "song", Size: reported}))
			if command, _, err := ReadFrame(peer); err != nil || command != PeerTransferResponse {
				t.Fatalf("transfer response: %d %v", command, err)
			}
			left, right := net.Pipe()
			defer right.Close()
			go client.serveFile(left)
			must(t, binary.Write(right, binary.LittleEndian, uint32(7)))
			var offset uint64
			must(t, binary.Read(right, binary.LittleEndian, &offset))
			want, sent, wantOffset := "stalenew", "new", uint64(5)
			if reported != 0 {
				want, sent, wantOffset = "next", "next", 0
			}
			if offset != wantOffset || resized != reported {
				t.Fatalf("offset %d resized %d, want %d and %d", offset, resized, wantOffset, reported)
			}
			_, err = right.Write([]byte(sent))
			must(t, err)
			must(t, <-result)
			if got, err := os.ReadFile(file.Name()); err != nil || string(got) != want {
				t.Fatalf("file = %q %v, want %q", got, err, want)
			}
		})
	}
}
