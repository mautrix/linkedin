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
	"slices"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

var (
	_ bridgev2.BackfillingNetworkAPI = (*LinkedInClient)(nil)
)

const (
	missingDataRetries    = 2
	maxEmptyBackfillPages = 5
)

func retryMissingData[T any](ctx context.Context, logMsg string, retriesLeft *int, fetch func() (T, error)) (T, error) {
	for attempt := 0; ; attempt++ {
		resp, err := fetch()
		if *retriesLeft <= 0 || !errors.Is(err, linkedingo.ErrMissingGraphQLData) {
			return resp, err
		}
		*retriesLeft--
		now := time.Now()
		retryIn := now.Truncate(time.Minute).Add(time.Minute).Sub(now) + time.Second
		zerolog.Ctx(ctx).Warn().Err(err).
			Int("attempt", attempt+1).
			Dur("retry_in", retryIn).
			Msg(logMsg)
		select {
		case <-time.After(retryIn):
		case <-ctx.Done():
			var zero T
			return zero, ctx.Err()
		}
	}
}

func (l *LinkedInClient) FetchMessages(ctx context.Context, fetchParams bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	log := zerolog.Ctx(ctx).With().Str("method", "fetch_messages").Logger()
	ctx = log.WithContext(ctx)

	portal, err := l.main.Bridge.GetPortalByKey(ctx, fetchParams.Portal.PortalKey)
	if err != nil {
		return nil, err
	}

	resp := bridgev2.FetchMessagesResponse{
		Forward:                 fetchParams.Forward,
		MarkRead:                true,
		AggressiveDeduplication: !fetchParams.Forward,
	}

	var stopAt time.Time
	var anchorID networkid.MessageID
	if fetchParams.AnchorMessage != nil {
		stopAt = fetchParams.AnchorMessage.Timestamp
		anchorID = fetchParams.AnchorMessage.ID
		log = log.With().Time("stop_at", stopAt).Logger()
	}

	convURN := linkedingo.NewURN(fetchParams.Portal.ID)
	l.conversationStateLock.Lock()
	lastRead := l.conversationLastRead[convURN]
	l.conversationStateLock.Unlock()

	messageRetries := missingDataRetries
	reactorRetries := missingDataRetries
	cursor := fetchParams.Cursor
	var hasOwnMessage bool

	for page := 0; ; page++ {
		var msgs *linkedingo.CollectionResponse[linkedingo.MessageMetadata, linkedingo.Message]
		if cursor != "" {
			msgs, err = retryMissingData(ctx, "LinkedIn returned no messages, retrying after the per-minute limit resets", &messageRetries, func() (*linkedingo.CollectionResponse[linkedingo.MessageMetadata, linkedingo.Message], error) {
				return l.client.GetMessagesWithPrevCursor(ctx, convURN, string(cursor), fetchParams.Count)
			})
		} else {
			before := time.Now()
			if !fetchParams.Forward && fetchParams.AnchorMessage != nil {
				before = fetchParams.AnchorMessage.Timestamp
			}
			msgs, err = retryMissingData(ctx, "LinkedIn returned no messages, retrying after the per-minute limit resets", &messageRetries, func() (*linkedingo.CollectionResponse[linkedingo.MessageMetadata, linkedingo.Message], error) {
				return l.client.GetMessagesBefore(ctx, convURN, before, fetchParams.Count)
			})
		}
		if err != nil {
			if page > 0 && cursor != fetchParams.Cursor && ctx.Err() == nil {
				log.Warn().Err(err).Msg("Failed to fetch next backfill page, saving cursor progress")
				resp.Cursor = cursor
				resp.HasMore = true
				break
			}
			return nil, err
		} else if len(msgs.Elements) == 0 {
			resp.Cursor = ""
			resp.HasMore = false
			break
		}

		nextCursor := networkid.PaginationCursor(msgs.Metadata.PrevCursor)
		resp.Cursor = nextCursor
		if fetchParams.Forward && slices.ContainsFunc(msgs.Elements, l.isOwnMessage) {
			hasOwnMessage = true
		}

		var skippedPage bool
		for _, msg := range msgs.Elements {
			log := log.With().Stringer("entity_urn", msg.EntityURN).Logger()
			ctx := log.WithContext(ctx)
			if anchorID != "" && msg.MessageID() == anchorID {
				skippedPage = true
				log.Debug().Msg("skipping anchor message")
				continue
			}
			if !stopAt.IsZero() {
				if fetchParams.Forward {
					if !msg.DeliveredAt.Time.After(stopAt) {
						log.Debug().Msg("skipping message before anchor message")
						continue
					}
				} else if !msg.DeliveredAt.Time.Before(stopAt) {
					skippedPage = true
					log.Debug().Msg("skipping message past anchor message")
					continue
				}
			}

			if msg.MessageBodyRenderFormat == linkedingo.MessageBodyRenderFormatRecalled {
				skippedPage = true
				continue
			}

			sender := l.makeSender(msg.Sender)

			intent, ok := portal.GetIntentFor(ctx, sender, l.userLogin, bridgev2.RemoteEventBackfill)
			if !ok {
				continue
			}
			converted, err := l.convertToMatrix(ctx, portal, intent, msg)
			if err != nil {
				return nil, err
			}

			backfillMessage := bridgev2.BackfillMessage{
				ConvertedMessage: converted,
				Sender:           sender,
				ID:               msg.MessageID(),
				Timestamp:        msg.DeliveredAt.Time,
				StreamOrder:      msg.DeliveredAt.UnixMilli(),
			}

			for _, rs := range msg.ReactionSummaries {
				reactors, err := retryMissingData(ctx, "LinkedIn returned no reactors, retrying after the per-minute limit resets", &reactorRetries, func() (*linkedingo.CollectionResponse[any, linkedingo.MessagingParticipant], error) {
					return l.client.GetReactors(ctx, msg.EntityURN, rs.Emoji)
				})
				if err != nil {
					log.Err(err).Msg("failed to get reactors")
					continue
				}
				for _, reactor := range reactors.Elements {
					backfillMessage.Reactions = append(backfillMessage.Reactions, &bridgev2.BackfillReaction{
						Sender:  l.makeSender(reactor),
						EmojiID: networkid.EmojiID(rs.Emoji),
						Emoji:   rs.Emoji,
					})
				}
			}

			resp.Messages = append(resp.Messages, &backfillMessage)

			if resp.MarkRead && msg.DeliveredAt.After(lastRead.Time) {
				resp.MarkRead = false
			}
		}

		if len(resp.Messages) > 0 {
			resp.HasMore = nextCursor == "" || nextCursor != cursor
			break
		}
		if fetchParams.Forward || !skippedPage || nextCursor == "" || nextCursor == cursor {
			resp.HasMore = false
			break
		}
		cursor = nextCursor
		if page+1 >= maxEmptyBackfillPages {
			resp.HasMore = true
			break
		}
	}

	if hasOwnMessage {
		portal.UpdateInfo(ctx, &bridgev2.ChatInfo{ExtraUpdates: markSentMessage}, l.userLogin, nil, time.Time{})
	}
	if !resp.MarkRead && !lastRead.Time.IsZero() {
		resp.ReadUpTo = lastRead.Time
	}
	if fetchParams.Forward && len(resp.Messages) > 0 {
		l.resyncBlockedPortalOnMessage(ctx, portal)
	}
	return &resp, nil
}
