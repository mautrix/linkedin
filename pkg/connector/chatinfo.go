package connector

import (
	"context"
	"fmt"
	"slices"

	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

var moderatorPL = 50
var replyDisabledSendPL = 75

func (l *LinkedInClient) GetChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	// This is not supported. All of the info should already be populated with
	// the information we get on a per-message basis.
	zerolog.Ctx(ctx).Warn().Msg("GetChatInfo called")
	return nil, nil
}

func (l *LinkedInClient) GetUserInfo(ctx context.Context, ghost *bridgev2.Ghost) (*bridgev2.UserInfo, error) {
	// This is not supported. All of the info should already be populated with
	// the information we get on a per-message basis.
	zerolog.Ctx(ctx).Warn().Msg("GetUserInfo called")
	return nil, nil
}

func (l *LinkedInClient) getAvatar(img *linkedingo.VectorImage) (avatar *bridgev2.Avatar) {
	if img == nil {
		return nil
	}
	return &bridgev2.Avatar{
		ID:     networkid.AvatarID(img.RootURL),
		Remove: img.RootURL == "",
		Get: func(ctx context.Context) ([]byte, error) {
			return l.client.DownloadBytes(ctx, img.GetLargestArtifactURL())
		},
	}
}

func (l *LinkedInClient) getMessagingParticipantUserInfo(participant linkedingo.MessagingParticipant) (ui bridgev2.UserInfo) {
	switch {
	case participant.ParticipantType.Member != nil:
		ui.Name = ptr.Ptr(l.main.Config.FormatDisplayname(DisplaynameParams{
			FirstName: participant.ParticipantType.Member.FirstName.Text,
			LastName:  participant.ParticipantType.Member.LastName.Text,
		}))
		ui.Avatar = l.getAvatar(participant.ParticipantType.Member.ProfilePicture)
		ui.Identifiers = []string{fmt.Sprintf("linkedin:%s", participant.EntityURN.ID())}
		if networkid.UserID(participant.EntityURN.ID()) == l.userID {
			ui.ExtraUpdates = l.makeRemoteProfileUpdater(participant.ParticipantType.Member)
		}
	case participant.ParticipantType.Organization != nil:
		ui.Name = ptr.Ptr(l.main.Config.FormatDisplayname(DisplaynameParams{
			Organization: participant.ParticipantType.Organization.Name.Text,
		}))
		ui.Avatar = l.getAvatar(participant.ParticipantType.Organization.Logo)
		ui.Identifiers = []string{fmt.Sprintf("linkedin:%s", participant.EntityURN.ID())}
	case participant.ParticipantType.Custom != nil:
		ui.Name = ptr.Ptr(l.main.Config.FormatDisplayname(DisplaynameParams{
			Organization: participant.ParticipantType.Custom.Name.Text,
		}))
		ui.Avatar = l.getAvatar(participant.ParticipantType.Custom.Image)
	case participant.ParticipantType.Agent != nil:
		ui.Name = ptr.Ptr(l.main.Config.FormatDisplayname(DisplaynameParams{
			Organization: participant.ParticipantType.Agent.Name.Text,
		}))
		ui.Avatar = l.getAvatar(participant.ParticipantType.Agent.ProfilePicture)
	}
	return
}

func (l *LinkedInClient) makeRemoteProfileUpdater(member *linkedingo.MemberParticipantInfo) func(context.Context, *bridgev2.Ghost) bool {
	return func(ctx context.Context, ghost *bridgev2.Ghost) bool {
		l.remoteProfileLock.Lock()
		defer l.remoteProfileLock.Unlock()
		name := l.userLogin.RemoteProfile.Name
		if member.FirstName.Text != "" || member.LastName.Text != "" {
			name = fmt.Sprintf("%s %s", member.FirstName.Text, member.LastName.Text)
		}
		if l.userLogin.RemoteProfile.Name == name && l.userLogin.RemoteProfile.Avatar == ghost.AvatarMXC {
			return false
		}
		l.userLogin.RemoteName = name
		l.userLogin.RemoteProfile.Name = name
		l.userLogin.RemoteProfile.Avatar = ghost.AvatarMXC
		err := l.userLogin.Save(ctx)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to save remote profile")
		}
		if l.userLogin.BridgeState.GetPrevUnsent().StateEvent == status.StateConnected {
			l.userLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
		}
		zerolog.Ctx(ctx).Info().Msg("Remote profile updated")
		return false
	}
}

func (l *LinkedInClient) conversationToChatInfo(conv linkedingo.Conversation) (ci bridgev2.ChatInfo, userInChat bool) {
	if conv.Title != "" {
		ci.Name = &conv.Title
	}

	// TODO: topic is probably headlineText of the conversation, or set it to the headline of the other user in the chat

	ci.Type = ptr.Ptr(database.RoomTypeDM)
	if conv.GroupChat {
		ci.Type = ptr.Ptr(database.RoomTypeDefault)
	}

	ci.CanBackfill = true
	if conv.State != "" {
		pending := conv.State == linkedingo.ConversationStatePending
		sentMessage := slices.ContainsFunc(conv.Messages.Elements, l.isOwnMessage)
		connected, known := l.connectionStatus(conv.ConversationParticipants)
		ci.ExtraUpdates = func(ctx context.Context, portal *bridgev2.Portal) bool {
			meta := portal.Metadata.(*PortalMetadata)
			changed := meta.Pending != pending || sentMessage && !meta.SentMessage
			meta.Pending = pending
			meta.SentMessage = meta.SentMessage || sentMessage
			if !known && portal.MXID != "" && needsAccept(portal) {
				return changed
			}
			if messageRequest := needsAccept(portal) && !connected; portal.MessageRequest != messageRequest {
				portal.MessageRequest = messageRequest
				changed = true
			}
			return changed
		}
	}

	ci.UserLocal = &bridgev2.UserLocalPortalInfo{}
	if slices.Contains(conv.Categories, "STARRED") {
		ci.UserLocal.Tag = ptr.Ptr(l.main.Config.PinnedTag)
	} else if slices.Contains(conv.Categories, "ARCHIVE") {
		ci.UserLocal.Tag = ptr.Ptr(l.main.Config.ArchiveTag)
	}
	if conv.NotificationStatus == linkedingo.NotificationStatusMute {
		ci.UserLocal.MutedUntil = ptr.Ptr(event.MutedForever)
	} else if conv.NotificationStatus == linkedingo.NotificationStatusActive {
		ci.UserLocal.MutedUntil = ptr.Ptr(bridgev2.Unmuted)
	}

	if conv.DisabledFeatures != nil {
		disabledFeatures := make([]linkedingo.ConversationFeature, 0, len(conv.DisabledFeatures))
		for _, feature := range conv.DisabledFeatures {
			disabledFeatures = append(disabledFeatures, feature.DisabledFeature)
		}
		slices.Sort(disabledFeatures)
		ci.ExtraUpdates = bridgev2.MergeExtraUpdaters(ci.ExtraUpdates, func(ctx context.Context, portal *bridgev2.Portal) bool {
			meta := portal.Metadata.(*PortalMetadata)
			if slices.Equal(meta.DisabledFeatures, disabledFeatures) {
				return false
			}
			meta.DisabledFeatures = disabledFeatures
			return true
		})
	}

	ci.Members = &bridgev2.ChatMemberList{
		IsFull:           true,
		TotalMemberCount: len(conv.ConversationParticipants),
		MemberMap:        map[networkid.UserID]bridgev2.ChatMember{},
		PowerLevels: &bridgev2.PowerLevelOverrides{
			Events: map[event.Type]int{
				event.StateRoomName: 0,
			},
		},
	}
	replyDisabled := slices.ContainsFunc(conv.DisabledFeatures, func(feature linkedingo.DisabledFeature) bool {
		return feature.DisabledFeature == linkedingo.ConversationFeatureReply
	})
	if conv.DisabledFeatures != nil {
		ci.Members.PowerLevels.EventsDefault = ptr.Ptr(0)
	}
	if replyDisabled {
		ci.Members.PowerLevels.EventsDefault = ptr.Ptr(replyDisabledSendPL)
		ci.Members.PowerLevels.Events[event.EventEncrypted] = 0
		ci.Members.PowerLevels.Events[event.EventReaction] = 0
		ci.Members.PowerLevels.Events[event.EventRedaction] = 0
		ci.Members.PowerLevels.Events[event.BeeperDeleteChat] = 0
		ci.Members.PowerLevels.Events[event.BeeperBlockUser] = 0
	}
	for _, participant := range conv.ConversationParticipants {
		userInChat = userInChat || networkid.UserID(participant.EntityURN.ID()) == l.userID
		sender := l.makeSender(participant)
		var powerLevel *int
		if sender.IsFromMe {
			powerLevel = ownPowerLevels(ci.Members.PowerLevels, replyDisabled, l.userLogin.UserMXID, l.main.Bridge.Matrix.FormatGhostMXID(sender.Sender))
		} else if replyDisabled {
			powerLevel = ptr.Ptr(replyDisabledSendPL)
		} else if conv.DisabledFeatures != nil {
			powerLevel = ptr.Ptr(0)
		}
		ci.Members.MemberMap[sender.Sender] = bridgev2.ChatMember{
			EventSender: sender,
			Membership:  event.MembershipJoin,
			UserInfo:    ptr.Ptr(l.getMessagingParticipantUserInfo(participant)),
			PowerLevel:  powerLevel,
		}
	}

	return
}

// ownPowerLevels sets the power levels of the user's own side of a
// conversation, and returns the level for the user's own member entry.
//
// bridgev2 gives the level of a member entry to the Matrix user AND to the
// ghost that sends for that member. With no double puppet, the user's own
// messages (live ones from another device, and every own message in a
// backfill) are sent by the user's own ghost. In a conversation with replies
// disabled, the send level is replyDisabledSendPL. A ghost at moderatorPL
// cannot post there, so the forward backfill stopped at the first own message
// with M_FORBIDDEN, and every later message of that batch was lost.
//
// So with replies disabled the own entry gets no level. The Matrix user keeps
// moderatorPL and stays read-only, and the own ghost gets the send level, so
// it can post the user's own history. Both go through ExtraUsers.
func ownPowerLevels(pls *bridgev2.PowerLevelOverrides, replyDisabled bool, userMXID, ownGhostMXID id.UserID) *int {
	if !replyDisabled {
		return ptr.Ptr(moderatorPL)
	}
	if userMXID != "" {
		pls.SetExtraUser(userMXID, moderatorPL)
	}
	if ownGhostMXID != "" {
		pls.SetExtraUser(ownGhostMXID, replyDisabledSendPL)
	}
	return nil
}

func (l *LinkedInClient) connectionStatus(participants []linkedingo.MessagingParticipant) (connected, known bool) {
	for _, participant := range participants {
		member := participant.ParticipantType.Member
		if networkid.UserID(participant.EntityURN.ID()) == l.userID {
			continue
		} else if member == nil {
			return false, true
		}
		switch member.Distance {
		case "":
			return false, false
		case linkedingo.MemberDistanceFirst:
			connected = true
		default:
			return false, true
		}
	}
	return connected, connected
}

func (l *LinkedInClient) isOwnMessage(msg linkedingo.Message) bool {
	return networkid.UserID(msg.Sender.EntityURN.ID()) == l.userID &&
		msg.MessageBodyRenderFormat != linkedingo.MessageBodyRenderFormatSystem &&
		msg.MessageBodyRenderFormat != linkedingo.MessageBodyRenderFormatRecalled
}

func needsAccept(portal *bridgev2.Portal) bool {
	meta := portal.Metadata.(*PortalMetadata)
	return meta.Pending && !meta.SentMessage
}

func markSentMessage(ctx context.Context, portal *bridgev2.Portal) bool {
	meta := portal.Metadata.(*PortalMetadata)
	if meta.SentMessage && !portal.MessageRequest {
		return false
	}
	meta.SentMessage = true
	portal.MessageRequest = false
	return true
}
