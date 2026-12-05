package ipc

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/catgirl-systems/oto/internal/config"
	"github.com/catgirl-systems/oto/internal/daemon"
)

func TestCommunityBuddiesEscapedCursorIPC(t *testing.T) {
	cfg := config.Default()
	cfg.Soulseek.Username, cfg.Soulseek.Password = "local", "local-only"
	client, _ := communityIPC(t, cfg, filepath.Join(t.TempDir(), "state.sqlite3"))
	ctx := context.Background()
	summary, err := client.CommunitySummary(ctx)
	must(t, err)
	prefix := strings.Repeat("&", 1023)
	for _, suffix := range []string{"a", "b"} {
		_, err := client.SetCommunityBuddy(ctx, daemon.CommunityBuddyRequest{CommunityIdentity: summary.CommunityIdentity, Username: prefix + suffix, Note: strings.Repeat("<", daemon.MaxCommunityBuddyNoteBytes)})
		must(t, err)
	}
	req := daemon.CommunityBuddiesRequest{CommunityIdentity: summary.CommunityIdentity, Sort: "note", Query: prefix, Limit: 1}
	first, err := client.CommunityBuddies(ctx, req)
	failIf(t, err != nil || len(first.Buddies) != 1 || len(first.NextCursor) <= 32768, "escaped cursor setup", err, len(first.NextCursor))
	req.Cursor = first.NextCursor
	second, err := client.CommunityBuddies(ctx, req)
	failIf(t, err != nil || len(second.Buddies) != 1 || second.Buddies[0].Username != prefix+"b" || second.NextCursor != "", "cannot consume generated maximum cursor", err)
}
