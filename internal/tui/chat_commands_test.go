package tui

import (
	"io"
	"testing"

	"github.com/catgirl-systems/oto/internal/daemon"
	"github.com/catgirl-systems/oto/internal/ipc"
)

func TestChatCommandRejectionVersusLostResponse(t *testing.T) {
	for _, rejected := range []bool{false, true} {
		m := model{}
		id := daemon.CommunityIdentity{Account: "a", Daemon: "d", Session: 1}
		m.community.summary.CommunityIdentity = id
		key := chatKey{kind: "private", target: "Alice"}
		m.community.chats.operation = 1
		m.community.chats.busy = true
		m.community.chats.drafts = map[chatKey]chatDraft{key: {text: "/unknown", requestID: "one"}}
		var err error = io.EOF
		if rejected {
			err = &ipc.HTTPError{StatusCode: 400, Message: "unknown command"}
		}
		m.applyChatCommand(chatCommandMsg{operation: 1, identity: id, key: key, requestID: "one", err: err})
		draft := m.community.chats.drafts[key]
		failIf(t, m.community.chats.busy || draft.text != "/unknown" || (draft.requestID == "") != rejected, rejected, draft)
	}
}
