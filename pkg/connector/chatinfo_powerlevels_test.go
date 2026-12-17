package connector

import (
	"testing"

	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

const (
	testUser     = id.UserID("@cs-0123456789abcdef:linkedin.example")
	testOwnGhost = id.UserID("@linkedin_me:linkedin.example")
	testPeer     = id.UserID("@linkedin_peer:linkedin.example")
	testBot      = id.UserID("@linkedinbot:linkedin.example")
)

// levelsAfterSync applies the overrides and the member levels in the order
// bridgev2 does (portal.go getInitialMemberList and syncParticipants): the
// overrides first, then each member level to the Matrix user and the ghost.
func levelsAfterSync(pls *bridgev2.PowerLevelOverrides, own, peer *int) *event.PowerLevelsEventContent {
	content := &event.PowerLevelsEventContent{Users: map[id.UserID]int{testBot: 9001}}
	pls.Apply(testBot, content)
	if own != nil {
		content.EnsureUserLevelAs(testBot, testUser, *own)
		content.EnsureUserLevelAs(testBot, testOwnGhost, *own)
	}
	if peer != nil {
		content.EnsureUserLevelAs(testBot, testPeer, *peer)
	}
	return content
}

func TestOwnGhostCanPostHistoryWhenRepliesAreDisabled(t *testing.T) {
	pls := &bridgev2.PowerLevelOverrides{
		Events:        map[event.Type]int{event.StateRoomName: 0},
		EventsDefault: ptr.Ptr(replyDisabledSendPL),
	}
	own := ownPowerLevels(pls, true, testUser, testOwnGhost)
	if own != nil {
		t.Fatalf("own member level = %d, want none (ExtraUsers carries it)", *own)
	}
	content := levelsAfterSync(pls, own, ptr.Ptr(replyDisabledSendPL))
	send := content.GetEventLevel(event.EventMessage)
	if got := content.GetUserLevel(testOwnGhost); got < send {
		t.Fatalf("own ghost level %d < send level %d: the backfill of own messages fails", got, send)
	}
	if got := content.GetUserLevel(testPeer); got < send {
		t.Fatalf("peer ghost level %d < send level %d", got, send)
	}
	if got := content.GetUserLevel(testUser); got >= send {
		t.Fatalf("Matrix user level %d >= send level %d: the conversation is not read-only", got, send)
	}
	if got := content.GetUserLevel(testUser); got != moderatorPL {
		t.Fatalf("Matrix user level = %d, want %d", got, moderatorPL)
	}
}

func TestOwnLevelsUnchangedWhenRepliesAreAllowed(t *testing.T) {
	pls := &bridgev2.PowerLevelOverrides{Events: map[event.Type]int{event.StateRoomName: 0}}
	own := ownPowerLevels(pls, false, testUser, testOwnGhost)
	if own == nil || *own != moderatorPL {
		t.Fatalf("own member level = %v, want %d", own, moderatorPL)
	}
	if len(pls.ExtraUsers) != 0 {
		t.Fatalf("ExtraUsers = %v, want none", pls.ExtraUsers)
	}
	content := levelsAfterSync(pls, own, nil)
	if got := content.GetUserLevel(testOwnGhost); got < content.GetEventLevel(event.EventMessage) {
		t.Fatalf("own ghost level %d cannot send", got)
	}
}

// A conversation that turns read-only after the room exists: the old own
// ghost level (moderator) is raised, and the Matrix user stays below the send
// level.
func TestOwnGhostIsRaisedInAnExistingRoom(t *testing.T) {
	pls := &bridgev2.PowerLevelOverrides{EventsDefault: ptr.Ptr(replyDisabledSendPL)}
	own := ownPowerLevels(pls, true, testUser, testOwnGhost)
	content := &event.PowerLevelsEventContent{Users: map[id.UserID]int{
		testBot:      9001,
		testUser:     moderatorPL,
		testOwnGhost: moderatorPL,
	}}
	if !pls.Apply(testBot, content) {
		t.Fatal("Apply reported no change")
	}
	if own != nil {
		t.Fatal("own member level must be empty")
	}
	if got := content.GetUserLevel(testOwnGhost); got != replyDisabledSendPL {
		t.Fatalf("own ghost level = %d, want %d", got, replyDisabledSendPL)
	}
	if got := content.GetUserLevel(testUser); got != moderatorPL {
		t.Fatalf("Matrix user level = %d, want %d", got, moderatorPL)
	}
}
