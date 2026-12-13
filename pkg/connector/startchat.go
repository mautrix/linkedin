package connector

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

var (
	_ bridgev2.GhostDMCreatingNetworkAPI   = (*LinkedInClient)(nil)
	_ bridgev2.GroupCreatingNetworkAPI     = (*LinkedInClient)(nil)
	_ bridgev2.IdentifierValidatingNetwork = (*LinkedInConnector)(nil)
	_ bridgev2.UserSearchingNetworkAPI     = (*LinkedInClient)(nil)
)

var ErrSearchRejected = bridgev2.RespError{
	ErrCode:    "FI.MAU.LINKEDIN.SEARCH_REJECTED",
	Err:        "LinkedIn rejected the search request",
	StatusCode: http.StatusBadRequest,
}

func (l *LinkedInConnector) ValidateUserID(uid networkid.UserID) bool {
	id := string(uid)
	return strings.HasPrefix(id, "ACoAA") && len(id) == 39
}

func (l *LinkedInClient) ResolveIdentifier(ctx context.Context, identifier string, createChat bool) (*bridgev2.ResolveIdentifierResponse, error) {
	id := networkid.UserID(identifier)
	if !l.main.ValidateUserID(id) {
		return nil, bridgev2.RespError(mautrix.MInvalidParam.WithMessage("Invalid LinkedIn user ID %q", identifier))
	}
	ghost, err := l.main.Bridge.GetGhostByID(ctx, id)
	if err != nil {
		return nil, err
	}
	var chat *bridgev2.CreateChatResponse
	if createChat {
		portal, _ := ghost.Bridge.GetDMPortal(ctx, l.userLogin.ID, id)
		if portal != nil {
			chat = &bridgev2.CreateChatResponse{
				PortalKey: portal.PortalKey,
			}
		} else if convs, err := l.client.GetConversationsByRecipient(ctx, linkedingo.NewURN(id).AsFsdProfile()); err == nil && len(convs) > 0 && !convs[0].GroupChat {
			chatInfo, _ := l.conversationToChatInfo(convs[0])
			chat = &bridgev2.CreateChatResponse{
				PortalKey:  l.makePortalKey(convs[0]),
				PortalInfo: &chatInfo,
			}
		} else {
			if err != nil {
				zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to look up existing DM conversation, creating a new one")
			}
			memberMap := make(bridgev2.ChatMemberMap, 2)
			for _, userID := range []networkid.UserID{l.userID, id} {
				memberMap.Set(bridgev2.ChatMember{
					EventSender: l.makeSender(linkedingo.MessagingParticipant{EntityURN: linkedingo.NewURN(userID).AsFsdProfile()}),
					Membership:  event.MembershipJoin,
				})
			}
			chat = &bridgev2.CreateChatResponse{
				PortalKey: l.makePendingDMPortalKey(id),
				PortalInfo: &bridgev2.ChatInfo{
					Type: ptr.Ptr(database.RoomTypeDM),
					Members: &bridgev2.ChatMemberList{
						IsFull:      true,
						OtherUserID: id,
						MemberMap:   memberMap,
					},
				},
			}
		}
	}
	return &bridgev2.ResolveIdentifierResponse{
		UserID: id,
		Ghost:  ghost,
		Chat:   chat,
	}, nil
}

func (l *LinkedInClient) CreateChatWithGhost(ctx context.Context, ghost *bridgev2.Ghost) (*bridgev2.CreateChatResponse, error) {
	resp, err := l.ResolveIdentifier(ctx, string(ghost.ID), true)
	if err != nil {
		return nil, err
	} else if resp == nil {
		return nil, nil
	}
	return resp.Chat, nil
}

func (l *LinkedInClient) CreateGroup(ctx context.Context, params *bridgev2.GroupCreateParams) (*bridgev2.CreateChatResponse, error) {
	chatInfo := &bridgev2.ChatInfo{
		Type: ptr.Ptr(database.RoomTypeDefault),
		Name: ptr.Ptr(params.Name.Name),
		Members: &bridgev2.ChatMemberList{
			MemberMap: map[networkid.UserID]bridgev2.ChatMember{},
		},
	}
	chat, err := l.createChat(ctx, chatInfo, params.Participants)
	if err != nil {
		return nil, wrapLinkedInRespError(fmt.Errorf("failed to create group chat: %w", err))
	}
	return chat, nil
}

func (l *LinkedInClient) createChat(ctx context.Context, chatInfo *bridgev2.ChatInfo, _participants []networkid.UserID) (*bridgev2.CreateChatResponse, error) {
	participants := make([]linkedingo.URN, len(_participants))
	for i, participant := range _participants {
		participants[i] = linkedingo.NewURN(participant).AsFsdProfile()
		sender := l.makeSender(linkedingo.MessagingParticipant{
			EntityURN: participants[i],
		})
		chatInfo.Members.MemberMap[sender.Sender] = bridgev2.ChatMember{
			EventSender: sender,
			Membership:  event.MembershipJoin,
		}
	}
	resp, err := l.client.NewChat(ctx, ptr.Val(chatInfo.Name), participants, linkedingo.SendMessageBody{Text: "New chat"}, nil, uuid.NewString())

	if err != nil {
		return nil, err
	}

	portalKey := networkid.PortalKey{
		ID:       networkid.PortalID(resp.Data.ConversationURN.String()),
		Receiver: l.userLogin.ID,
	}
	chatInfo.ExtraUpdates = markSentMessage
	return &bridgev2.CreateChatResponse{
		PortalKey:  portalKey,
		PortalInfo: chatInfo,
	}, nil
}

func (l *LinkedInClient) claimPendingDM(ctx context.Context, conv linkedingo.Conversation) {
	if conv.GroupChat {
		return
	}
	for _, participant := range conv.ConversationParticipants {
		userID := networkid.UserID(participant.EntityURN.ID())
		if userID == l.userID {
			continue
		}
		pending, err := l.main.Bridge.GetExistingPortalByKey(ctx, l.makePendingDMPortalKey(userID))
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to get pending DM portal")
		} else if pending != nil && pending.MXID != "" {
			l.reIDPendingDM(ctx, userID, conv.EntityURN)
		}
		return
	}
}

func (l *LinkedInClient) reIDPendingDM(ctx context.Context, userID networkid.UserID, conversationURN linkedingo.URN) *bridgev2.Portal {
	log := zerolog.Ctx(ctx).With().Stringer("conversation_urn", conversationURN).Logger()
	result, portal, err := l.main.Bridge.ReIDPortal(ctx, l.makePendingDMPortalKey(userID), networkid.PortalKey{
		ID:       networkid.PortalID(conversationURN.String()),
		Receiver: l.userLogin.ID,
	})
	if err != nil {
		log.Err(err).Msg("Failed to move pending DM to LinkedIn conversation")
		return nil
	}
	log.Debug().Stringer("result", result).Msg("Moved pending DM to LinkedIn conversation")
	if result == bridgev2.ReIDResultSourceReIDd || result == bridgev2.ReIDResultTargetDeletedAndSourceReIDd {
		portal.UpdateBridgeInfo(ctx)
	}
	return portal
}

func (l *LinkedInClient) SearchUsers(ctx context.Context, query string) (resp []*bridgev2.ResolveIdentifierResponse, err error) {
	log := zerolog.Ctx(ctx).With().Str("action", "search_users").Str("query", query).Logger()

	results, err := l.client.Search(ctx, query)
	var respErr *linkedingo.ResponseError
	if errors.As(err, &respErr) && respErr.StatusCode == http.StatusBadRequest {
		return nil, fmt.Errorf("%w: %w", ErrSearchRejected, err)
	} else if err != nil {
		return nil, wrapLinkedInRespError(err)
	}
	log.Debug().Int("result_count", len(results)).Msg("Resolving search results")

	for _, result := range results {
		res, err := l.ResolveIdentifier(ctx, result.ProfileURN.ID(), false)
		if err != nil {
			log.Err(err).Str("profile_id", result.ProfileURN.ID()).Msg("Failed to resolve search result")
			return nil, err
		}
		res.UserInfo = &bridgev2.UserInfo{
			Name: ptr.Ptr(l.main.Config.FormatDisplayname(DisplaynameParams{
				FirstName: result.FirstName,
				LastName:  result.LastName,
			})),
			Avatar:      l.getAvatar(result.ProfilePicture),
			Identifiers: []string{fmt.Sprintf("linkedin:%s", result.ProfileURN.ID())},
		}
		resp = append(resp, res)
	}

	return resp, nil
}
