package ipc

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/catgirl-systems/oto/internal/config"
	"github.com/catgirl-systems/oto/internal/daemon"
)

func TestCommunityEscapedMetadataPageBudgets(t *testing.T) {
	cfg := config.Default()
	cfg.Soulseek.Username, cfg.Soulseek.Password = "local", "local-only"
	client, _ := communityIPC(t, cfg, filepath.Join(t.TempDir(), "state.sqlite3"))
	ctx := context.Background()
	summary, err := client.CommunitySummary(ctx)
	must(t, err)
	id := summary.CommunityIdentity
	for i := 0; i < 200; i++ {
		_, err := client.SetCommunityBuddy(ctx, daemon.CommunityBuddyRequest{CommunityIdentity: id, Username: fmt.Sprintf("u%03d", i), Note: strings.Repeat("<", 4096)})
		must(t, err)
		if _, err := client.SetCommunityInterest(ctx, daemon.CommunityInterestRequest{CommunityIdentity: id, Item: strings.Repeat("<", 1020) + fmt.Sprintf("%04d", i), Opinion: "like"}); err != nil {
			t.Fatal(err)
		}
	}
	total, pages := 0, 0
	for cursor := ""; ; {
		page, err := client.CommunityBuddies(ctx, daemon.CommunityBuddiesRequest{CommunityIdentity: id, Cursor: cursor, Limit: 200, Sort: "note"})
		must(t, err)
		total += len(page.Buddies)
		pages++
		cursor = page.NextCursor
		if cursor == "" {
			break
		}
		failIf(t, pages > 200, "buddy pagination loop")
	}
	failIf(t, total != 200 || pages < 2, "buddy byte paging", total, pages)
	total, pages = 0, 0
	for cursor := ""; ; {
		page, err := client.CommunityInterests(ctx, daemon.CommunityInterestsRequest{CommunityIdentity: id, Cursor: cursor, Limit: 200})
		must(t, err)
		total += len(page.Interests)
		pages++
		cursor = page.NextCursor
		if cursor == "" {
			break
		}
		failIf(t, pages > 200, "interest pagination loop")
	}
	failIf(t, total != 200 || pages < 2, "interest byte paging", total, pages)
}
