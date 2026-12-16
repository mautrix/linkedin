// mautrix-linkedin - A Matrix-LinkedIn puppeting bridge.
// Copyright (C) 2025 Sumner Evans
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package connector

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/util/ffmpeg"
	"go.mau.fi/util/jsontime"
	"go.mau.fi/util/variationselector"

	"go.mau.fi/mautrix-linkedin/pkg/connector/matrixfmt"
	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

var (
	_ bridgev2.DeleteChatHandlingNetworkAPI   = (*LinkedInClient)(nil)
	_ bridgev2.EditHandlingNetworkAPI         = (*LinkedInClient)(nil)
	_ bridgev2.MarkedUnreadHandlingNetworkAPI = (*LinkedInClient)(nil)
	_ bridgev2.MembershipHandlingNetworkAPI   = (*LinkedInClient)(nil)
	_ bridgev2.MuteHandlingNetworkAPI         = (*LinkedInClient)(nil)
	_ bridgev2.ReactionHandlingNetworkAPI     = (*LinkedInClient)(nil)
	_ bridgev2.RedactionHandlingNetworkAPI    = (*LinkedInClient)(nil)
	_ bridgev2.ReadReceiptHandlingNetworkAPI  = (*LinkedInClient)(nil)
	_ bridgev2.RoomNameHandlingNetworkAPI     = (*LinkedInClient)(nil)
	_ bridgev2.TagHandlingNetworkAPI          = (*LinkedInClient)(nil)
	_ bridgev2.TypingHandlingNetworkAPI       = (*LinkedInClient)(nil)
)

func getMediaFilename(content *event.MessageEventContent) (filename string) {
	if content.FileName != "" {
		filename = content.FileName
	} else {
		filename = content.Body
	}
	return filename
}

var ErrNotLoggedIn = bridgev2.WrapErrorInStatus(fmt.Errorf("you're %w", bridgev2.ErrNotLoggedIn)).
	WithSendNotice(true).WithIsCertain(true).WithErrorAsMessage()

var ErrReplyDisabled = bridgev2.WrapErrorInStatus(errors.New("conversation has replies disabled")).
	WithMessage("LinkedIn doesn't allow replies in this conversation").
	WithErrorReason(event.MessageStatusUnsupported).
	WithStatus(event.MessageStatusFail).
	WithIsCertain(true).
	WithSendNotice(true)

func (l *LinkedInClient) HandleMatrixMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (*bridgev2.MatrixMessageResponse, error) {
	if !l.IsLoggedIn() {
		return nil, ErrNotLoggedIn
	} else if slices.Contains(msg.Portal.Metadata.(*PortalMetadata).DisabledFeatures, linkedingo.ConversationFeatureReply) {
		return nil, ErrReplyDisabled
	}
	l.resyncUserBlock(ctx, msg.Portal, time.Now().Add(-time.Hour))
	pendingUserID, isPendingDM := parsePendingDMPortalID(msg.Portal.ID)
	conversationURN := linkedingo.NewURN(msg.Portal.ID)

	// Handle emotes by adding a "*" and the user's name to the message
	if msg.Content.MsgType == event.MsgEmote {
		msg.Content.EnsureHasHTML()
		msg.Content.Body = fmt.Sprintf("* %s %s", l.userLogin.RemoteName, msg.Content.Body)
		msg.Content.FormattedBody = fmt.Sprintf(`* <a href="https://matrix.to/#/%s">%s</a> %s`, l.userLogin.UserMXID, l.userLogin.RemoteName, msg.Content.FormattedBody)
		msg.Content.Mentions = &event.Mentions{UserIDs: []id.UserID{l.userLogin.UserMXID}}
	}

	var renderContent []linkedingo.SendRenderContent
	var progressiveStreamsContent []linkedingo.SendProgressiveStreams
	var urls []linkedingo.SendURL
	var artifacts []linkedingo.SendArtifacts

	if msg.Content.MsgType.IsMedia() {
		err := l.main.Bridge.Bot.DownloadMediaToFile(ctx, msg.Content.URL, msg.Content.File, false, func(f *os.File) error {

			attachmentType := linkedingo.MediaUploadTypeFileAttachment
			switch msg.Content.MsgType {
			case event.MsgImage:
				attachmentType = linkedingo.MediaUploadTypePhotoAttachment
			case event.MsgVideo:
				attachmentType = linkedingo.MediaUploadTypeVideoAttachment
			case event.MsgAudio:
				attachmentType = linkedingo.MediaUploadTypeVoiceMessage
			}

			filename := getMediaFilename(msg.Content)
			mime := msg.Content.GetInfo().MimeType
			if msg.Content.MsgType == event.MsgAudio && msg.Content.MSC3245Voice != nil && mime != "audio/mp4" {
				if !ffmpeg.Supported() {
					return bridgev2.WrapErrorInStatus(errors.New("ffmpeg is required to send voice message")).
						WithMessage("voice messages aren't supported right now").
						WithIsCertain(true).
						WithSendNotice(true).
						WithErrorReason(event.MessageStatusUnsupported).
						WithStatus(event.MessageStatusFail)
				}
				outPath, err := ffmpeg.ConvertPath(ctx, f.Name(), ".m4a", []string{}, []string{"-c:a", "aac", "-b:a", "32k"}, false)
				if err != nil {
					return fmt.Errorf("%w: %w", bridgev2.ErrMediaConvertFailed, err)
				}
				defer os.Remove(outPath)
				f, err = os.Open(outPath)
				if err != nil {
					return err
				}
				defer f.Close()
				msg.Content.Info.MimeType = "audio/mp4"
				filename += ".m4a"
			}

			fileInfo, err := f.Stat()
			if err != nil {
				return err
			}
			msg.Content.Info.Size = int(fileInfo.Size())

			urn, err := l.client.UploadMedia(ctx, attachmentType, filename, msg.Content.Info.MimeType, msg.Content.Info.Size, f)
			if err != nil {
				return wrapLinkedInError(err)
			}

			switch msg.Content.MsgType {
			//handle video attachment
			case event.MsgVideo:
				id := uuid.New()
				blob_string := "blob:https://www.linkedin.com/" + id.String()

				urls = append(urls, linkedingo.SendURL{
					URL: blob_string,
				})

				progressiveStreamsContent = append(progressiveStreamsContent, linkedingo.SendProgressiveStreams{
					BitRate:            0,
					Height:             0,
					MediaType:          msg.Content.Info.MimeType,
					Size:               msg.Content.Info.Size,
					Width:              0,
					StreamingLocations: urls,
				})

				artifacts = append(artifacts, linkedingo.SendArtifacts{
					Width:  0,
					Height: 0,
				})

				thumbnails := linkedingo.SendThumbnail{
					RootUrl:   "",
					Artifacts: artifacts,
				}

				renderContent = append(renderContent, linkedingo.SendRenderContent{
					Video: &linkedingo.SendVideo{
						Media:              urn,
						Thumbnail:          thumbnails,
						TrackingID:         urn,
						ProgressiveStreams: progressiveStreamsContent,
					},
				})
			case event.MsgAudio:
				renderContent = append(renderContent, linkedingo.SendRenderContent{
					Audio: &linkedingo.SendAudio{
						AssetURN: urn,
						ByteSize: msg.Content.Info.Size,
					},
				})
			default:
				renderContent = append(renderContent, linkedingo.SendRenderContent{
					File: &linkedingo.SendFile{
						AssetURN:  urn,
						Name:      filename,
						MediaType: msg.Content.Info.MimeType,
						ByteSize:  msg.Content.Info.Size,
					},
				})
			}
			return nil
		})
		if err != nil {
			return nil, wrapConversionError(err)
		}
	}

	if msg.ReplyTo != nil {
		intent := l.userLogin.Bridge.Matrix.GhostIntent(l.userID)
		evt, err := intent.GetEvent(ctx, msg.Event.RoomID, msg.ReplyTo.MXID)
		if err != nil {
			zerolog.Ctx(ctx).Debug().Err(err).Stringer("romm_id", msg.Event.RoomID).Stringer("event_id", msg.ReplyTo.MXID).Msg("failed to get ReplyTo event")
		}
		if evt != nil {
			body := matrixfmt.Parse(ctx, l.matrixParser, evt.Content.AsMessage())
			renderContent = append(renderContent, linkedingo.SendRenderContent{
				RepliedMessageContent: &linkedingo.SendRepliedMessage{
					OriginalSenderURN:  linkedingo.NewURN(string(msg.ReplyTo.SenderID)).WithPrefix("urn:li:msg_messagingParticipant:urn:li:fsd_profile"),
					OriginalSendAt:     jsontime.UnixMilli{Time: msg.ReplyTo.Timestamp},
					OriginalMessageURN: linkedingo.NewURN(string(msg.ReplyTo.ID)),
					MessageBody: linkedingo.AttributedText{
						Text: body.Text,
					},
				},
			})
		}
	}
	transactionID := string(msg.InputTransactionID)
	if transactionID == "" {
		transactionID = uuid.NewString()
	}
	var conversationState linkedingo.ConversationState
	if msg.Portal.MessageRequest || needsAccept(msg.Portal) {
		conversationState = linkedingo.ConversationStateAccepted
	}
	body := matrixfmt.Parse(ctx, l.matrixParser, msg.Content)
	var resp *linkedingo.MessageSentResponse
	var err error
	if isPendingDM {
		resp, err = l.client.NewChat(ctx, "", []linkedingo.URN{linkedingo.NewURN(pendingUserID).AsFsdProfile()}, body, renderContent, transactionID)
	} else {
		resp, err = l.client.SendMessage(ctx, conversationURN, body, renderContent, transactionID, conversationState)
	}
	if err != nil {
		return nil, wrapLinkedInError(err)
	}
	if isPendingDM && !resp.Data.ConversationURN.IsEmpty() {
		result, portal, err := l.main.Bridge.ReIDPortal(ctx, msg.Portal.PortalKey, networkid.PortalKey{
			ID:       networkid.PortalID(resp.Data.ConversationURN.String()),
			Receiver: l.userLogin.ID,
		})
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Stringer("conversation_urn", resp.Data.ConversationURN).Msg("Failed to re-ID pending DM portal")
		} else if result == bridgev2.ReIDResultSourceTombstonedIntoTarget {
			return &bridgev2.MatrixMessageResponse{Pending: true}, nil
		} else if result == bridgev2.ReIDResultSourceReIDd || result == bridgev2.ReIDResultTargetDeletedAndSourceReIDd {
			portal.UpdateBridgeInfo(ctx)
		}
	}
	msg.Portal.UpdateInfo(ctx, &bridgev2.ChatInfo{ExtraUpdates: markSentMessage}, l.userLogin, nil, time.Time{})
	return &bridgev2.MatrixMessageResponse{
		DB: &database.Message{
			ID:        resp.Data.MessageID(),
			MXID:      msg.Event.ID,
			Room:      msg.Portal.PortalKey,
			SenderID:  l.userID,
			Timestamp: resp.Data.DeliveredAt.Time,
		},
		StreamOrder: resp.Data.DeliveredAt.UnixMilli(),
	}, nil
}

func (l *LinkedInClient) HandleMatrixEdit(ctx context.Context, msg *bridgev2.MatrixEdit) error {
	if !l.IsLoggedIn() {
		return ErrNotLoggedIn
	}
	return wrapLinkedInError(l.client.EditMessage(ctx, linkedingo.NewURN(msg.EditTarget.ID), matrixfmt.Parse(ctx, l.matrixParser, msg.Content)))
}

func (l *LinkedInClient) HandleMatrixMessageRemove(ctx context.Context, msg *bridgev2.MatrixMessageRemove) error {
	if !l.IsLoggedIn() {
		return ErrNotLoggedIn
	}
	return wrapLinkedInError(l.client.RecallMessage(ctx, linkedingo.NewURN(msg.TargetMessage.ID)))
}

func (l *LinkedInClient) PreHandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (bridgev2.MatrixReactionPreResponse, error) {
	fullyQualifiedEmoji := variationselector.FullyQualify(msg.Content.RelatesTo.Key)
	emojiID := networkid.EmojiID(fullyQualifiedEmoji)
	zerolog.Ctx(ctx).Debug().
		Str("conversion_direction", "to_linkedin").
		Str("handler", "pre_handle_matrix_reaction").
		Str("key", msg.Content.RelatesTo.Key).
		Str("emoji_id", string(emojiID)).
		Msg("Pre-handled reaction")

	return bridgev2.MatrixReactionPreResponse{
		SenderID: l.userID,
		EmojiID:  emojiID,
		Emoji:    fullyQualifiedEmoji,
	}, nil
}

func (l *LinkedInClient) HandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (reaction *database.Reaction, err error) {
	if !l.IsLoggedIn() {
		return nil, ErrNotLoggedIn
	}
	return &database.Reaction{}, wrapLinkedInError(l.client.SendReaction(ctx, linkedingo.NewURN(msg.TargetMessage.ID), msg.PreHandleResp.Emoji))
}

func (l *LinkedInClient) HandleMatrixReactionRemove(ctx context.Context, msg *bridgev2.MatrixReactionRemove) error {
	return wrapLinkedInError(l.client.RemoveReaction(ctx, linkedingo.NewURN(msg.TargetReaction.MessageID), string(msg.TargetReaction.EmojiID)))
}

func (l *LinkedInClient) HandleMatrixReadReceipt(ctx context.Context, msg *bridgev2.MatrixReadReceipt) error {
	if !l.IsLoggedIn() {
		return ErrNotLoggedIn
	}
	if _, ok := parsePendingDMPortalID(msg.Portal.ID); ok {
		return nil
	}
	_, err := l.client.MarkConversationRead(ctx, linkedingo.NewURN(msg.Portal.ID))
	return wrapLinkedInError(err)
}

func (l *LinkedInClient) HandleMarkedUnread(ctx context.Context, msg *bridgev2.MatrixMarkedUnread) error {
	if !l.IsLoggedIn() {
		return ErrNotLoggedIn
	}
	if _, ok := parsePendingDMPortalID(msg.Portal.ID); ok {
		return nil
	}
	conversationURN := linkedingo.NewURN(msg.Portal.ID)
	var err error
	if msg.Content.Unread {
		_, err = l.client.MarkConversationUnread(ctx, conversationURN)
	} else {
		_, err = l.client.MarkConversationRead(ctx, conversationURN)
	}
	return wrapLinkedInError(err)
}

func (l *LinkedInClient) HandleRoomTag(ctx context.Context, msg *bridgev2.MatrixRoomTag) error {
	if !l.IsLoggedIn() {
		return ErrNotLoggedIn
	}
	if _, ok := parsePendingDMPortalID(msg.Portal.ID); ok {
		return nil
	}
	_, isFavorite := msg.Content.Tags[event.RoomTagFavourite]
	err := l.client.SetConversationStarred(ctx, linkedingo.NewURN(msg.Portal.ID), isFavorite)
	if !isFavorite && responseStatusCode(err) == http.StatusInternalServerError {
		return nil
	}
	return wrapLinkedInError(err)
}

func (l *LinkedInClient) HandleMute(ctx context.Context, msg *bridgev2.MatrixMute) error {
	if !l.IsLoggedIn() {
		return ErrNotLoggedIn
	}
	if _, ok := parsePendingDMPortalID(msg.Portal.ID); ok {
		return nil
	}
	status := linkedingo.NotificationStatusActive
	if msg.Content.IsMuted() && msg.Content.GetMutedUntilTime() == event.MutedForever {
		status = linkedingo.NotificationStatusMute
	}
	err := l.client.SetNotificationStatus(ctx, linkedingo.NewURN(msg.Portal.ID), status)
	return wrapLinkedInError(err)
}

func (l *LinkedInClient) HandleMatrixTyping(ctx context.Context, msg *bridgev2.MatrixTyping) error {
	if !l.IsLoggedIn() {
		return ErrNotLoggedIn
	}
	if _, ok := parsePendingDMPortalID(msg.Portal.ID); ok {
		return nil
	} else if msg.IsTyping && msg.Type == bridgev2.TypingTypeText {
		return wrapLinkedInError(l.client.StartTyping(ctx, linkedingo.NewURN(msg.Portal.ID)))
	}
	return nil
}

func (l *LinkedInClient) HandleMatrixDeleteChat(ctx context.Context, chat *bridgev2.MatrixDeleteChat) error {
	if _, ok := parsePendingDMPortalID(chat.Portal.ID); ok {
		return nil
	}
	err := l.client.DeleteConversation(ctx, linkedingo.NewURN(chat.Portal.ID))
	if responseStatusCode(err) == http.StatusNotFound {
		zerolog.Ctx(ctx).Debug().Msg("Conversation not found on LinkedIn, deleting portal anyway")
		return nil
	}
	return wrapLinkedInError(err)
}

func (l *LinkedInClient) HandleMatrixRoomName(ctx context.Context, msg *bridgev2.MatrixRoomName) (bool, error) {
	if _, ok := parsePendingDMPortalID(msg.Portal.ID); ok {
		return false, nil
	}
	err := l.client.RenameConversation(ctx, linkedingo.NewURN(msg.Portal.ID), msg.Content.Name)
	if err != nil {
		return false, wrapLinkedInError(err)
	}
	return true, nil
}

func (l *LinkedInClient) HandleMatrixMembership(ctx context.Context, msg *bridgev2.MatrixMembershipChange) (*bridgev2.MatrixMembershipResult, error) {
	if msg.Portal.RoomType == database.RoomTypeDM {
		return nil, nil
	}

	var participants []linkedingo.URN
	switch target := msg.Target.(type) {
	case *bridgev2.Ghost:
		participants = []linkedingo.URN{linkedingo.NewURN(target.ID)}
	case *bridgev2.UserLogin:
		participants = []linkedingo.URN{linkedingo.NewURN(target.ID)}
	}

	var err error
	switch msg.Type {
	case bridgev2.Invite:
		err = l.client.AddParticipants(ctx, linkedingo.NewURN(msg.Portal.ID), participants)
	case bridgev2.Kick, bridgev2.Leave:
		err = l.client.RemoveParticipants(ctx, linkedingo.NewURN(msg.Portal.ID), participants)
	}

	return nil, wrapLinkedInError(err)
}
