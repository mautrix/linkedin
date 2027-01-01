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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"strings"

	"github.com/rs/zerolog"
	"go.mau.fi/util/jsontime"
	"go.mau.fi/util/shape"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-linkedin/pkg/connector/linkedinfmt"
	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

type contextKey int

const (
	contextKeyMsgID contextKey = iota
	contextKeyPartID
)

func (l *LinkedInClient) convertToMatrix(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, msg linkedingo.Message) (*bridgev2.ConvertedMessage, error) {
	var cm bridgev2.ConvertedMessage
	var textPart *bridgev2.ConvertedMessagePart

	if len(msg.Body.Text) > 0 {
		content, err := linkedinfmt.Parse(ctx, msg.Body.Text, msg.Body.Attributes, l.linkedinFmtParams)
		if err != nil {
			return nil, err
		}

		textPart = &bridgev2.ConvertedMessagePart{Type: event.EventMessage, Content: content}
		cm.Parts = []*bridgev2.ConvertedMessagePart{textPart}
	}

	if msg.Subject != "" {
		if textPart == nil {
			textPart = &bridgev2.ConvertedMessagePart{Type: event.EventMessage, Content: &event.MessageEventContent{MsgType: event.MsgText}}
			cm.Parts = []*bridgev2.ConvertedMessagePart{textPart}
		}
		textPart.Content.EnsureHasHTML()
		subjectHTML := fmt.Sprintf("<strong>%s</strong>", html.EscapeString(msg.Subject))
		if textPart.Content.Body == "" {
			textPart.Content.Body = msg.Subject
			textPart.Content.FormattedBody = subjectHTML
		} else {
			textPart.Content.Body = msg.Subject + "\n\n" + textPart.Content.Body
			textPart.Content.FormattedBody = subjectHTML + "<br><br>" + textPart.Content.FormattedBody
		}
	}

	ctx = context.WithValue(ctx, contextKeyMsgID, msg.MessageID())
	for i, rc := range msg.RenderContent {
		partID := networkid.PartID(fmt.Sprintf("part_%d", i))
		ctx := context.WithValue(ctx, contextKeyPartID, partID)
		var err error
		var part *bridgev2.ConvertedMessagePart
		switch {
		case rc.Audio != nil:
			part, err = l.convertAudioToMatrix(ctx, portal, intent, rc.Audio)
		case rc.AwayMessage != nil:
			l.convertAwayMessageToMatrix(ctx, &cm, &textPart, rc.AwayMessage)
		case rc.CallMessageContent != nil:
			convertCallToMatrix(&cm, &textPart, rc.CallMessageContent)
		case rc.ExternalMedia != nil:
			part, err = l.convertExternalMediaToMatrix(ctx, portal, intent, rc.ExternalMedia)
		case rc.File != nil:
			part, err = l.convertFileToMatrix(ctx, portal, intent, rc.File)
		case rc.ForwardedMessage != nil:
			if textPart == nil {
				content := &event.MessageEventContent{
					MsgType: event.MsgText,
					Body:    "",
				}
				textPart = &bridgev2.ConvertedMessagePart{Type: event.EventMessage, Content: content}
				cm.Parts = append(cm.Parts, textPart)
			}
			var senderName string
			sender := rc.ForwardedMessage.OriginalSender.ParticipantType
			switch {
			case sender.Member != nil:
				senderName = fmt.Sprintf("%s %s:", sender.Member.FirstName.Text, sender.Member.LastName.Text)
			case sender.Organization != nil:
				senderName = fmt.Sprintf("%s:", sender.Organization.Name.Text)
			}
			content, err := linkedinfmt.Parse(ctx, rc.ForwardedMessage.ForwardedBody.Text, rc.ForwardedMessage.ForwardedBody.Attributes, l.linkedinFmtParams)
			if err == nil {
				textPart.Content.EnsureHasHTML()
				content.EnsureHasHTML()
				textPart.Content.FormattedBody += fmt.Sprintf("<blockquote><p><strong>%s</strong></p>%s<p>%s</p></blockquote>",
					html.EscapeString(senderName),
					content.FormattedBody,
					event.TextToHTML(rc.ForwardedMessage.FooterText.Text))
				textPart.Content.Body += fmt.Sprintf("\n>%s\n%s\n%s",
					senderName,
					content.Body,
					rc.ForwardedMessage.FooterText.Text)
			} else {
				zerolog.Ctx(ctx).Debug().Err(err).Msg("failed to parse ForwardedMessage body")
			}
		case rc.HostURNData != nil:
			part, err = l.convertHostURNToMatrix(ctx, portal, intent, rc.HostURNData, rc.Raw, textPart)
		case rc.RepliedMessageContent != nil:
			cm.ReplyTo = &networkid.MessageOptionalPartID{
				MessageID: rc.RepliedMessageContent.OriginalMessage.MessageID(),
			}
		case rc.UnavailableContent != nil:
			convertUnavailableContentToMatrix(&cm, &textPart, rc.UnavailableContent)
		case rc.VectorImage != nil:
			part, err = l.convertVectorImageToMatrix(ctx, portal, intent, rc.VectorImage)
		case rc.Video != nil:
			part, err = l.convertVideoToMatrix(ctx, portal, intent, rc.Video, rc.Raw)
		case rc.VideoMeeting != nil:
			convertVideoMeetingToMatrix(&cm, &textPart, msg, rc.VideoMeeting)
		default:
			zerolog.Ctx(ctx).Warn().
				Int("render_content_index", i).
				Strs("render_content_shape", shape.JSON(rc.Raw, 4)).
				Msg("Unhandled renderContent")
		}
		if err != nil {
			return nil, err
		} else if part != nil {
			cm.Parts = append(cm.Parts, part)
		}
	}

	cm.MergeCaption()

	if len(cm.Parts) == 0 && msg.RenderContentFallback != "" && msg.MessageBodyRenderFormat != linkedingo.MessageBodyRenderFormatRecalled {
		appendNotice(&cm, &textPart, msg.RenderContentFallback)
	}
	if len(cm.Parts) == 0 {
		zerolog.Ctx(ctx).Warn().
			Str("body_text", msg.Body.Text).
			Int("render_content_count", len(msg.RenderContent)).
			Str("render_format", string(msg.MessageBodyRenderFormat)).
			Stringer("message_urn", msg.EntityURN).
			Msg("Message conversion resulted in empty parts")
	}

	return &cm, nil
}

func appendToText(cm *bridgev2.ConvertedMessage, textPart **bridgev2.ConvertedMessagePart, msgType event.MessageType, body, html string) {
	if *textPart == nil {
		*textPart = &bridgev2.ConvertedMessagePart{
			Type:    event.EventMessage,
			Content: &event.MessageEventContent{MsgType: msgType, Body: body, Format: event.FormatHTML, FormattedBody: html},
		}
		cm.Parts = append(cm.Parts, *textPart)
		return
	}
	(*textPart).Content.EnsureHasHTML()
	(*textPart).Content.Body += "\n\n" + body
	(*textPart).Content.FormattedBody += "<br><br>" + html
}

func appendNotice(cm *bridgev2.ConvertedMessage, textPart **bridgev2.ConvertedMessagePart, lines ...string) {
	body := strings.Join(lines, "\n")
	appendToText(cm, textPart, event.MsgNotice, body, event.TextToHTML(body))
}

func (l *LinkedInClient) convertAwayMessageToMatrix(ctx context.Context, cm *bridgev2.ConvertedMessage, textPart **bridgev2.ConvertedMessagePart, away *linkedingo.AwayMessage) {
	if away.Text.Text == "" || (*textPart != nil && (*textPart).Content.Body == away.Text.Text) {
		return
	}
	content, err := linkedinfmt.Parse(ctx, away.Text.Text, away.Text.Attributes, l.linkedinFmtParams)
	if err != nil {
		zerolog.Ctx(ctx).Debug().Err(err).Msg("failed to parse away message text")
		return
	}
	content.EnsureHasHTML()
	if away.FooterText.Text != "" {
		content.Body += "\n\n" + away.FooterText.Text
		content.FormattedBody += "<br><br><em>" + event.TextToHTML(away.FooterText.Text) + "</em>"
	}
	appendToText(cm, textPart, event.MsgText, content.Body, content.FormattedBody)
}

func convertCallToMatrix(cm *bridgev2.ConvertedMessage, textPart **bridgev2.ConvertedMessagePart, call *linkedingo.CallMessage) {
	body := "Call"
	if call.CallStatus == linkedingo.CallStatusMissed {
		body = "Missed call"
	}
	appendNotice(cm, textPart, body)
}

func convertUnavailableContentToMatrix(cm *bridgev2.ConvertedMessage, textPart **bridgev2.ConvertedMessagePart, content *linkedingo.UnavailableContent) {
	body := "This content is currently unavailable."
	if content.UnavailableReason.Text != "" {
		body = content.UnavailableReason.Text
	}
	appendNotice(cm, textPart, body)
}

func convertVideoMeetingToMatrix(cm *bridgev2.ConvertedMessage, textPart **bridgev2.ConvertedMessagePart, msg linkedingo.Message, meeting *linkedingo.VideoMeeting) {
	lines := []string{"Video meeting"}
	conversationID := msg.Conversation.EntityURN.ID()
	if conversationID == "" {
		conversationID = msg.ConversationURN.ID()
	}
	threadID := strings.TrimSuffix(conversationID[strings.LastIndex(conversationID, ",")+1:], ")")
	if meeting.VideoMeeting != nil && meeting.VideoMeeting.EntityURN.ID() != "" && threadID != "" {
		lines = append(lines, fmt.Sprintf("Join video meeting: https://www.linkedin.com/thread/%s/conference/%s", threadID, meeting.VideoMeeting.EntityURN.ID()))
	}
	appendNotice(cm, textPart, lines...)
}

func (l *LinkedInClient) convertEditToMatrix(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, existing []*database.Message, msg linkedingo.Message) (*bridgev2.ConvertedEdit, error) {
	editHash, err := getEditHash(msg)
	if err != nil {
		return nil, err
	}
	if existingMeta, ok := existing[0].Metadata.(*MessageMetadata); ok && bytes.Equal(existingMeta.EditHash, editHash) {
		return nil, fmt.Errorf("%w: edit body is unchanged", bridgev2.ErrIgnoringRemoteEvent)
	}
	if len(existing) != 1 {
		return nil, fmt.Errorf("editing a message that was bridged as multiple parts is not supported")
	}
	converted, err := l.convertToMatrix(ctx, portal, intent, msg)
	if err != nil {
		return nil, err
	}
	if len(converted.Parts) != 1 {
		return nil, fmt.Errorf("editing a message in a way that creates multiple parts is not supported")
	}

	editPart := converted.Parts[0].ToEditPart(existing[0])
	meta, ok := editPart.Part.Metadata.(*MessageMetadata)
	if !ok || meta == nil {
		meta = &MessageMetadata{}
		editPart.Part.Metadata = meta
	}
	meta.EditHash = editHash
	return &bridgev2.ConvertedEdit{
		ModifiedParts: []*bridgev2.ConvertedEditPart{editPart},
	}, nil
}

func (l *LinkedInClient) convertUnbridgedEditToMatrix(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, msg linkedingo.Message) (*bridgev2.ConvertedMessage, error) {
	newer, err := l.main.Bridge.DB.Message.GetFirstNonFakePartAfterTime(ctx, portal.PortalKey, msg.DeliveredAt.Time)
	if err != nil {
		return nil, fmt.Errorf("failed to check for messages after edit target: %w", err)
	} else if newer != nil {
		return nil, fmt.Errorf("%w: edit target not found and newer messages are already bridged", bridgev2.ErrIgnoringRemoteEvent)
	}
	editHash, err := getEditHash(msg)
	if err != nil {
		return nil, err
	}
	converted, err := l.convertToMatrix(ctx, portal, intent, msg)
	if err != nil {
		return nil, err
	}
	for _, part := range converted.Parts {
		meta, ok := part.DBMetadata.(*MessageMetadata)
		if !ok || meta == nil {
			meta = &MessageMetadata{}
			part.DBMetadata = meta
		}
		meta.EditHash = editHash
	}
	zerolog.Ctx(ctx).Debug().Msg("Edit target was never bridged, bridging edited message as a new message")
	return converted, nil
}

func getEditHash(msg linkedingo.Message) ([]byte, error) {
	bodyJSON, err := json.Marshal(msg.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal edit body: %w", err)
	}
	editHash := sha256.Sum256(bodyJSON)
	return editHash[:], nil
}

func (l *LinkedInClient) convertToDirectMedia(ctx context.Context, portal *bridgev2.Portal, content *event.MessageEventContent, url string, expiresAt jsontime.UnixMilli) (*bridgev2.ConvertedMessagePart, error) {
	msgID := ctx.Value(contextKeyMsgID).(networkid.MessageID)
	var partID networkid.PartID
	if ctx.Value(contextKeyPartID) != nil {
		partID = ctx.Value(contextKeyPartID).(networkid.PartID)
	}
	mediaID := MakeMediaID(l.userLogin.ID, msgID, partID)
	var err error
	content.URL, err = l.main.Bridge.Matrix.GenerateContentURI(ctx, mediaID)
	if err != nil {
		return nil, err
	}
	directMediaMeta := &DirectMediaMeta{
		MimeType:  content.Info.MimeType,
		URL:       url,
		ExpiresAt: expiresAt,
	}
	return &bridgev2.ConvertedMessagePart{
		ID:      partID,
		Type:    event.EventMessage,
		Content: content,
		DBMetadata: &MessageMetadata{
			DirectMediaMeta: directMediaMeta,
		},
	}, nil
}

func (l *LinkedInClient) convertAudioToMatrix(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, audio *linkedingo.AudioMetadata) (cmp *bridgev2.ConvertedMessagePart, err error) {
	info, filename, err := l.client.GetAudioFileInfo(ctx, audio)
	if err != nil {
		return nil, err
	}
	info.Duration = int(audio.Duration.Milliseconds())
	content := &event.MessageEventContent{
		Info:    &info,
		MsgType: event.MsgAudio,
		Body:    filename,
		MSC1767Audio: &event.MSC1767Audio{
			Duration: int(audio.Duration.Milliseconds()),
		},
		MSC3245Voice: &event.MSC3245Voice{},
	}

	if l.main.DirectMedia {
		return l.convertToDirectMedia(ctx, portal, content, audio.URL, jsontime.UnixMilli{})
	}

	content.URL, content.File, err = intent.UploadMediaStream(ctx, portal.MXID, 0, true, func(w io.Writer) (*bridgev2.FileStreamResult, error) {
		err := l.client.Download(ctx, w, audio.URL)
		return &bridgev2.FileStreamResult{MimeType: content.Info.MimeType}, err
	})

	return &bridgev2.ConvertedMessagePart{
		Type:    event.EventMessage,
		Content: content,
	}, err
}

func (l *LinkedInClient) convertExternalMediaToMatrix(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, media *linkedingo.ExternalMedia) (cmp *bridgev2.ConvertedMessagePart, err error) {
	content := &event.MessageEventContent{
		Info:    &event.FileInfo{MimeType: "image/gif"},
		MsgType: event.MsgImage,
		Body:    media.Title,
	}

	if l.main.DirectMedia {
		return l.convertToDirectMedia(ctx, portal, content, media.Media.URL, jsontime.UnixMilli{})
	}

	content.URL, content.File, err = intent.UploadMediaStream(ctx, portal.MXID, 0, true, func(w io.Writer) (*bridgev2.FileStreamResult, error) {
		err := l.client.Download(ctx, w, media.Media.URL)
		return &bridgev2.FileStreamResult{MimeType: content.Info.MimeType}, err
	})

	return &bridgev2.ConvertedMessagePart{
		Type:    event.EventMessage,
		Content: content,
	}, err
}

func (l *LinkedInClient) convertFileToMatrix(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, attachment *linkedingo.FileAttachment) (cmp *bridgev2.ConvertedMessagePart, err error) {
	content := &event.MessageEventContent{
		Info: &event.FileInfo{
			MimeType: attachment.MediaType,
			Size:     attachment.ByteSize,
		},
		MsgType: event.MsgFile,
		Body:    attachment.Name,
	}

	if l.main.DirectMedia {
		return l.convertToDirectMedia(ctx, portal, content, attachment.URL, jsontime.UnixMilli{})
	}

	content.URL, content.File, err = intent.UploadMediaStream(ctx, portal.MXID, int64(attachment.ByteSize), true, func(w io.Writer) (*bridgev2.FileStreamResult, error) {
		err := l.client.Download(ctx, w, attachment.URL)
		return &bridgev2.FileStreamResult{
			FileName: attachment.Name,
			MimeType: content.Info.MimeType,
		}, err
	})

	return &bridgev2.ConvertedMessagePart{
		Type:    event.EventMessage,
		Content: content,
	}, err
}

func (l *LinkedInClient) convertHostURNToMatrix(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, hostURNData *linkedingo.HostURNData, raw json.RawMessage, textPart *bridgev2.ConvertedMessagePart) (cmp *bridgev2.ConvertedMessagePart, err error) {
	if hostURNData.Type != "FEED_UPDATE" || hostURNData.HostURN.IsEmpty() {
		zerolog.Ctx(ctx).Debug().
			Any("hostUrnData", hostURNData).
			Strs("render_content_shape", shape.JSON(raw, 4)).
			Msg("Unhandled hostUrnData")
		return nil, nil
	}
	data, err := l.client.GetFeedDashUpdates(ctx, hostURNData.HostURN)
	if err != nil {
		return nil, err
	}

	// urn:li:fsd_update:(urn:li:activity:id,MESSAGING_RESHARE,EMPTY,DEFAULT,false)
	updateID := hostURNData.HostURN.String()
	index := strings.Index(updateID, "(")
	updateID = updateID[index+1:]
	index = strings.Index(updateID, ",")
	updateID = updateID[:index]

	url := "https://www.linkedin.com/feed/update/" + updateID
	linkPreview := event.BeeperLinkPreview{
		LinkPreview: event.LinkPreview{
			CanonicalURL: url,
		},
		MatchedURL: url,
	}
	if data.Actor != nil {
		linkPreview.Title = data.Actor.Name.Text
	}
	if data.Commentary != nil {
		text, ok := data.Commentary.Text.(string)
		if !ok {
			if commentary, ok := data.Commentary.Text.(map[string]any); ok {
				if text, ok = commentary["text"].(string); !ok {
					zerolog.Ctx(ctx).Debug().
						Strs("commentary_keys", shape.Keys(commentary)).
						Msg("Unexpected commentary text shape")
				}
			}
		}
		linkPreview.LinkPreview.Description = text
	}
	var imageURL string
	if data.Thumbnail != nil {
		imageURL = data.Thumbnail.GetLargestArtifactURL()
	} else if data.Content != nil {
		var image *linkedingo.Image
		if data.Content.ArticleComponent != nil && data.Content.ArticleComponent.LargeImage != nil {
			image = data.Content.ArticleComponent.LargeImage
		} else if data.Content.ImageComponent != nil && len(data.Content.ImageComponent.Images) > 0 {
			image = &data.Content.ImageComponent.Images[0]
		}
		if image != nil && len(image.Attributes) > 0 && image.Attributes[0].DetailData != nil && image.Attributes[0].DetailData.VectorImage != nil {
			imageURL = image.Attributes[0].DetailData.VectorImage.GetLargestArtifactURL()
		}
	}
	if imageURL != "" {
		linkPreview.LinkPreview.ImageURL, linkPreview.ImageEncryption, err = intent.UploadMediaStream(ctx, portal.MXID, 0, false, func(w io.Writer) (*bridgev2.FileStreamResult, error) {
			err := l.client.Download(ctx, w, imageURL)
			if err != nil {
				return nil, err
			}
			return &bridgev2.FileStreamResult{
				MimeType: linkPreview.ImageType,
				FileName: "image.jpeg",
			}, nil
		})
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("failed to upload post thumbnail")
		}
	}

	if textPart == nil {
		content := event.MessageEventContent{
			MsgType:            event.MsgText,
			Body:               url,
			BeeperLinkPreviews: []*event.BeeperLinkPreview{&linkPreview},
		}
		return &bridgev2.ConvertedMessagePart{
			Type:    event.EventMessage,
			Content: &content,
		}, nil
	} else {
		textPart.Content.Body += " " + url
		if textPart.Content.FormattedBody != "" {
			textPart.Content.FormattedBody += fmt.Sprintf(` <a href="%s">%s</a>`, html.EscapeString(url), html.EscapeString(url))
		}
		textPart.Content.BeeperLinkPreviews = []*event.BeeperLinkPreview{&linkPreview}
		return nil, nil
	}
}

func (l *LinkedInClient) convertVectorImageToMatrix(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, img *linkedingo.VectorImage) (cmp *bridgev2.ConvertedMessagePart, err error) {
	info, filename, err := l.client.GetVectorImageFileInfo(ctx, img)
	if err != nil {
		return nil, err
	}
	content := &event.MessageEventContent{
		Info:    &info,
		MsgType: event.MsgImage,
		Body:    filename,
	}

	if l.main.DirectMedia {
		return l.convertToDirectMedia(ctx, portal, content, img.GetLargestArtifactURL(), img.GetLargestArtifact().ExpiresAt)
	}

	// TODO use smallest artifact version for thumbnail?

	content.URL, content.File, err = intent.UploadMediaStream(ctx, portal.MXID, int64(info.Size), true, func(w io.Writer) (*bridgev2.FileStreamResult, error) {
		err := l.client.Download(ctx, w, img.GetLargestArtifactURL())
		return &bridgev2.FileStreamResult{MimeType: content.Info.MimeType}, err
	})

	return &bridgev2.ConvertedMessagePart{
		Type:    event.EventMessage,
		Content: content,
	}, err
}

func (l *LinkedInClient) convertVideoToMatrix(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, video *linkedingo.VideoPlayMetadata, raw json.RawMessage) (cmp *bridgev2.ConvertedMessagePart, err error) {
	if len(video.ProgressiveStreams) == 0 {
		zerolog.Ctx(ctx).Warn().
			Strs("render_content_shape", shape.JSON(raw, 4)).
			Msg("VideoPlayMetadata had no ProgressiveStreams")
		return nil, fmt.Errorf("VideoPlayMetadata had no ProgressiveStreams")
	}
	stream := video.ProgressiveStreams[0]
	if len(stream.StreamingLocations) == 0 {
		zerolog.Ctx(ctx).Warn().
			Strs("render_content_shape", shape.JSON(raw, 4)).
			Msg("VideoPlayMetadata had no StreamingLocations")
		return nil, fmt.Errorf("VideoPlayMetadata had no StreamingLocations")
	}

	content := &event.MessageEventContent{
		Info: &event.FileInfo{
			MimeType: stream.MediaType,
			Width:    stream.Width,
			Height:   stream.Height,
			Duration: int(video.Duration.Milliseconds()),
			Size:     stream.Size,
		},
		MsgType: event.MsgVideo,
		Body:    "video",
	}

	if video.Thumbnail != nil {
		part, err := l.convertVectorImageToMatrix(ctx, portal, intent, video.Thumbnail)
		if err != nil {
			return nil, err
		}
		content.Info.ThumbnailInfo = part.Content.Info
		content.Info.ThumbnailURL = part.Content.URL
		content.Info.ThumbnailFile = part.Content.File
	}

	if l.main.DirectMedia {
		return l.convertToDirectMedia(ctx, portal, content, stream.StreamingLocations[0].URL, jsontime.UnixMilli{})
	}

	content.URL, content.File, err = intent.UploadMediaStream(ctx, portal.MXID, 0, true, func(w io.Writer) (*bridgev2.FileStreamResult, error) {
		err := l.client.Download(ctx, w, stream.StreamingLocations[0].URL)
		return &bridgev2.FileStreamResult{MimeType: content.Info.MimeType}, err
	})

	return &bridgev2.ConvertedMessagePart{
		Type:    event.EventMessage,
		Content: content,
	}, err
}
