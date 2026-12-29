package connector

import (
	"context"
	"errors"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"

	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

func (l *LinkedInClient) onTransientDisconnect(ctx context.Context, err error) {
	zerolog.Ctx(ctx).Err(err).Msg("failed to read from event stream")
	l.userLogin.BridgeState.Send(status.BridgeState{
		StateEvent: status.StateTransientDisconnect,
		Error:      "linkedin-transient-disconnect",
		Message:    "Lost connection to LinkedIn, reconnecting",
		Info:       map[string]any{"go_error": err.Error()},
	})
}

func (l *LinkedInClient) onBadCredentials(ctx context.Context, err error) {
	zerolog.Ctx(ctx).Err(err).Msg("bad credentials")
	l.userLogin.BridgeState.Send(status.BridgeState{
		StateEvent: status.StateBadCredentials,
		Error:      "linkedin-bad-credentials",
		Message:    "Logged out of LinkedIn, please log in again",
		Info:       map[string]any{"go_error": err.Error()},
	})
	if errors.Is(err, linkedingo.ErrTokenInvalidated) {
		l.cookieLock.Lock()
		l.userLogin.Metadata.(*UserLoginMetadata).Cookies.Clear()
		err = l.userLogin.Save(ctx)
		l.cookieLock.Unlock()
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("failed to clear cookies after token invalidation")
		}
	}
	// Disconnect in the background so we don't deadlock against the realtime loop which calls this
	go l.Disconnect()
}

func (l *LinkedInClient) onDecoratedEvent(ctx context.Context, decoratedEvent *linkedingo.DecoratedEvent) {
	log := zerolog.Ctx(ctx).With().
		Str("decorated_event_id", decoratedEvent.ID).
		Stringer("topic", decoratedEvent.Topic).
		Time("left_server_at", decoratedEvent.LeftServerAt.Time).
		Logger()
	log.Debug().Msg("Received decorated event")

	data := decoratedEvent.Payload.Data

	// The topics are always of the form "urn:li-realtime:TOPIC_NAME:<topic_dependent>"
	switch decoratedEvent.Topic.NthPrefixPart(2) {
	case linkedingo.RealtimeEventTopicConversations, linkedingo.RealtimeEventTopicTabBadgeUpdate:
		var conv *linkedingo.Conversation
		if data.DecoratedConversation != nil {
			conv = &data.DecoratedConversation.Result
		}
		l.onRealtimeConversations(ctx, conv)
	case linkedingo.RealtimeEventTopicConversationDelete:
		if data.DecoratedConversationDelete == nil {
			log.Warn().Str("payload_type", data.Type).Msg("Realtime event has no decoration")
			return
		}
		l.onRealtimeConversationDelete(ctx, data.DecoratedConversationDelete.Result)
	case linkedingo.RealtimeEventTopicMessages:
		if data.DecoratedMessage == nil {
			log.Warn().Str("payload_type", data.Type).Msg("Realtime event has no decoration")
			return
		}
		l.onRealtimeMessage(ctx, data.DecoratedMessage.Result)
	case linkedingo.RealtimeEventTopicTypingIndicators:
		if data.DecoratedTypingIndicator == nil {
			log.Warn().Str("payload_type", data.Type).Msg("Realtime event has no decoration")
			return
		}
		l.onRealtimeTypingIndicator(decoratedEvent)
	case linkedingo.RealtimeEventTopicMessageSeenReceipts:
		if data.DecoratedSeenReceipt == nil {
			log.Warn().Str("payload_type", data.Type).Msg("Realtime event has no decoration")
			return
		}
		l.onRealtimeMessageSeenReceipts(ctx, data.DecoratedSeenReceipt.Result)
	case linkedingo.RealtimeEventTopicMessageReactionSummaries:
		if data.DecoratedReactionSummary == nil {
			log.Warn().Str("payload_type", data.Type).Msg("Realtime event has no decoration")
			return
		}
		l.onRealtimeReactionSummaries(ctx, data.DecoratedReactionSummary.Result)
	case linkedingo.RealtimeEventTopicReplySuggestionV2, linkedingo.RealtimeEventTopicSecondaryPreviewBanner, linkedingo.RealtimeEventTopicMemberVerification:
		log.Debug().Msg("Ignoring event topic")
	default:
		log.Warn().Msg("Unsupported event topic")
	}
}

func (l *LinkedInClient) onRealtimeConversations(ctx context.Context, conv *linkedingo.Conversation) {
	if conv != nil {
		convs := []linkedingo.Conversation{*conv}
		l.handleConversations(ctx, convs, new(int), nil)
	} else {
		l.getConversationsBySyncToken(ctx)
	}

}

func (l *LinkedInClient) onRealtimeConversationDelete(ctx context.Context, conv linkedingo.Conversation) {
	l.main.Bridge.QueueRemoteEvent(l.userLogin, &simplevent.ChatDelete{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventChatDelete,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.Stringer("entity_urn", conv.EntityURN)
			},
			PortalKey: l.makePortalKey(conv),
		},
	})
}

func (l *LinkedInClient) onRealtimeMessage(ctx context.Context, msg linkedingo.Message) {
	log := zerolog.Ctx(ctx)
	log.Trace().
		Str("body_text", msg.Body.Text).
		Int("render_content_count", len(msg.RenderContent)).
		Str("render_format", string(msg.MessageBodyRenderFormat)).
		Stringer("sender_urn", msg.Sender.EntityURN).
		Stringer("message_urn", msg.EntityURN).
		Stringer("conversation_urn", msg.Conversation.EntityURN).
		Msg("Processing realtime message")
	if !msg.EntityURN.IsEmpty() && l.startDeliveryAck(msg.EntityURN) {
		go l.acknowledgeDelivery(ctx, msg.EntityURN)
	}
	if msg.Conversation.EntityURN.IsEmpty() {
		log.Debug().
			Stringer("message_urn", msg.EntityURN).
			Str("render_format", string(msg.MessageBodyRenderFormat)).
			Msg("Ignoring realtime message without conversation")
		return
	}
	meta := simplevent.EventMeta{
		LogContext: func(c zerolog.Context) zerolog.Context {
			return c.
				Stringer("entity_urn", msg.EntityURN).
				Stringer("sender", msg.Sender.EntityURN)
		},
		PortalKey:    l.makePortalKey(msg.Conversation),
		Sender:       l.makeSender(msg.Sender),
		Timestamp:    msg.DeliveredAt.Time,
		StreamOrder:  msg.DeliveredAt.UnixMilli(),
		CreatePortal: true,
	}

	if msg.MessageBodyRenderFormat == linkedingo.MessageBodyRenderFormatRecalled {
		l.main.Bridge.QueueRemoteEvent(l.userLogin, &simplevent.MessageRemove{
			EventMeta:     meta.WithType(bridgev2.RemoteEventMessageRemove).WithCreatePortal(false),
			TargetMessage: msg.MessageID(),
		})
		return
	}

	chatInfo, _ := l.conversationToChatInfo(msg.Conversation)
	if l.isOwnMessage(msg) {
		chatInfo.ExtraUpdates = bridgev2.MergeExtraUpdaters(chatInfo.ExtraUpdates, markSentMessage)
	}
	l.main.Bridge.QueueRemoteEvent(l.userLogin, &simplevent.ChatResync{
		EventMeta: meta.WithType(bridgev2.RemoteEventChatResync),
		ChatInfo:  &chatInfo,
	})

	evt := simplevent.Message[linkedingo.Message]{
		ID:                 msg.MessageID(),
		TargetMessage:      msg.MessageID(),
		Data:               msg,
		ConvertMessageFunc: l.convertToMatrix,
		ConvertEditFunc:    l.convertEditToMatrix,
	}
	switch msg.MessageBodyRenderFormat {
	case linkedingo.MessageBodyRenderFormatDefault:
		if l.isOwnMessage(msg) && !msg.DeliveredAt.IsZero() {
			evt.EventMeta = meta.WithType(bridgev2.RemoteEventMessageUpsert)
			evt.HandleExistingFunc = func(_ context.Context, _ *bridgev2.Portal, _ bridgev2.MatrixAPI, existing []*database.Message, msg linkedingo.Message) (bridgev2.UpsertResult, error) {
				var saveParts bool
				for _, part := range existing {
					if !part.Timestamp.Equal(msg.DeliveredAt.Time) {
						part.Timestamp = msg.DeliveredAt.Time
						saveParts = true
					}
				}
				return bridgev2.UpsertResult{SaveParts: saveParts}, nil
			}
		} else {
			evt.EventMeta = meta.WithType(bridgev2.RemoteEventMessage)
		}
	case linkedingo.MessageBodyRenderFormatEdited:
		editEvt := evt
		editEvt.EventMeta = meta.WithType(bridgev2.RemoteEventEdit)
		evt.EventMeta = meta.WithType(bridgev2.RemoteEventMessageUpsert)
		evt.ConvertMessageFunc = l.convertUnbridgedEditToMatrix
		evt.HandleExistingFunc = func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, existing []*database.Message, msg linkedingo.Message) (bridgev2.UpsertResult, error) {
			return bridgev2.UpsertResult{SubEvents: []bridgev2.RemoteEvent{&editEvt}}, nil
		}
	case linkedingo.MessageBodyRenderFormatSystem:
		log.Info().Msg("Ignoring system message")
		return
	default:
		log.Warn().Str("message_body_render_format", string(msg.MessageBodyRenderFormat)).Msg("Unknown render format")
	}
	evt.PreHandleFunc = l.resyncBlockedPortalOnMessage
	l.main.Bridge.QueueRemoteEvent(l.userLogin, &evt)
}

const ackedMessageTTL = time.Hour

func (l *LinkedInClient) startDeliveryAck(messageURN linkedingo.URN) bool {
	l.ackedMessagesLock.Lock()
	defer l.ackedMessagesLock.Unlock()
	now := time.Now()
	if ackedAt, ok := l.ackedMessages[messageURN]; ok && now.Sub(ackedAt) < ackedMessageTTL {
		return false
	}
	if l.ackedMessages == nil {
		l.ackedMessages = make(map[linkedingo.URN]time.Time)
	} else if len(l.ackedMessages) >= 1000 {
		for urn, ackedAt := range l.ackedMessages {
			if now.Sub(ackedAt) >= ackedMessageTTL {
				delete(l.ackedMessages, urn)
			}
		}
	}
	l.ackedMessages[messageURN] = now
	return true
}

func (l *LinkedInClient) acknowledgeDelivery(ctx context.Context, messageURN linkedingo.URN) {
	err := l.client.AcknowledgeDelivery(ctx, linkedingo.DeliveryMechanismRealtime, messageURN)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Stringer("message_urn", messageURN).Msg("Failed to acknowledge message delivery")
		l.ackedMessagesLock.Lock()
		delete(l.ackedMessages, messageURN)
		l.ackedMessagesLock.Unlock()
	}
}

func (l *LinkedInClient) onRealtimeTypingIndicator(decoratedEvent *linkedingo.DecoratedEvent) {
	typingIndicator := decoratedEvent.Payload.Data.DecoratedTypingIndicator.Result
	meta := simplevent.EventMeta{
		Type: bridgev2.RemoteEventTyping,
		LogContext: func(c zerolog.Context) zerolog.Context {
			return c.
				Stringer("conversation_urn", typingIndicator.Conversation.EntityURN).
				Stringer("typing_participant_urn", typingIndicator.TypingParticipant.EntityURN)
		},
		PortalKey: l.makePortalKey(typingIndicator.Conversation),
		Sender:    l.makeSender(typingIndicator.TypingParticipant),
		Timestamp: decoratedEvent.LeftServerAt.Time,
	}

	l.main.Bridge.QueueRemoteEvent(l.userLogin, &simplevent.Typing{
		EventMeta: meta,
		Timeout:   10 * time.Second,
		Type:      bridgev2.TypingTypeText,
	})
}

func (l *LinkedInClient) onRealtimeMessageSeenReceipts(ctx context.Context, receipt linkedingo.SeenReceipt) {
	log := zerolog.Ctx(ctx)
	part, err := l.main.Bridge.DB.Message.GetLastPartByID(ctx, l.userLogin.ID, receipt.Message.MessageID())
	if err != nil {
		log.Err(err).Msg("failed to get read message")
		return
	} else if part == nil {
		log.Debug().Msg("couldn't find read message")
		return
	}
	l.main.Bridge.QueueRemoteEvent(l.userLogin, &simplevent.Receipt{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventReadReceipt,
			LogContext: func(c zerolog.Context) zerolog.Context {
				return c.
					Time("seen_at", receipt.SeenAt.Time).
					Stringer("message_urn", receipt.Message.EntityURN).
					Stringer("typing_participant_urn", receipt.SeenByParticipant.EntityURN)
			},
			PortalKey: part.Room,
			Sender:    l.makeSender(receipt.SeenByParticipant),
			Timestamp: receipt.SeenAt.Time,
		},
		LastTarget: receipt.Message.MessageID(),
	})
}

func (l *LinkedInClient) onRealtimeReactionSummaries(ctx context.Context, summary linkedingo.RealtimeReactionSummary) {
	messageData, err := l.main.Bridge.DB.Message.GetFirstPartByID(context.TODO(), l.userLogin.ID, summary.Message.MessageID())
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("failed to get reacted to message")
		return
	} else if messageData == nil {
		zerolog.Ctx(ctx).Warn().Msg("couldn't find reacted to message")
		return
	}

	meta := simplevent.EventMeta{
		Type: bridgev2.RemoteEventReaction,
		LogContext: func(c zerolog.Context) zerolog.Context {
			return c.
				Stringer("message_id", summary.Message.EntityURN).
				Stringer("sender", summary.Actor.EntityURN)
		},
		PortalKey:     messageData.Room,
		Timestamp:     time.Now(),
		Sender:        l.makeSender(summary.Actor),
		PreHandleFunc: l.resyncBlockedPortalOnMessage,
	}
	if !summary.ReactionAdded {
		meta.Type = bridgev2.RemoteEventReactionRemove
	}

	l.main.Bridge.QueueRemoteEvent(l.userLogin, &simplevent.Reaction{
		EventMeta:     meta,
		EmojiID:       networkid.EmojiID(summary.ReactionSummary.Emoji),
		Emoji:         summary.ReactionSummary.Emoji,
		TargetMessage: summary.Message.MessageID(),
	})
}
