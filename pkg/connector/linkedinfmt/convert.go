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

package linkedinfmt

import (
	"context"
	"html"
	"slices"

	"github.com/rs/zerolog"
	"golang.org/x/exp/maps"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

type UserInfo struct {
	MXID id.UserID
	Name string
}

type FormatParams struct {
	GetMXIDByURN func(ctx context.Context, entityURN linkedingo.URN) (id.UserID, error)
}

type formatContext struct {
	IsInCodeblock bool
}

func (ctx formatContext) TextToHTML(text string) string {
	if ctx.IsInCodeblock {
		return html.EscapeString(text)
	}
	return event.TextToHTML(text)
}

func Parse(ctx context.Context, message string, attributes []linkedingo.Attribute, params FormatParams) (content *event.MessageEventContent, err error) {
	log := zerolog.Ctx(ctx).With().Str("func", "Parse").Logger()
	content = &event.MessageEventContent{
		MsgType:  event.MsgText,
		Body:     message,
		Mentions: &event.Mentions{},
	}
	if len(attributes) == 0 {
		return content, nil
	}

	lrt := &LinkedRangeTree{}
	mentions := map[id.UserID]struct{}{}
	charArr := []rune(message)
	maxLength := len(charArr)
	slices.SortFunc(attributes, func(l, r linkedingo.Attribute) int {
		if l.Start-r.Start == 0 {
			return r.Length - l.Length
		}
		return l.Start - r.Start
	})
	for _, a := range attributes {
		if a.Start < 0 || a.Length <= 0 || a.Start >= maxLength {
			log.Warn().
				Int("start", a.Start).
				Int("length", a.Length).
				Int("text_length", maxLength).
				Str("attribute_kind", attributeKindName(a.AttributeKind)).
				Bool("at_newline", a.Start >= 0 && a.Start < maxLength && charArr[a.Start] == '\n').
				Msg("Skipping attribute outside of text")
			continue
		}
		br := BodyRange{
			Start:  a.Start,
			Length: a.Length,
		}.TruncateEnd(maxLength)
		switch {
		case a.AttributeKind.Bold != nil:
			br.Value = Style{Type: StyleBold}
		case a.AttributeKind.Entity != nil:
			urn := a.AttributeKind.Entity.URN
			var userInfo UserInfo
			userInfo.MXID, err = params.GetMXIDByURN(ctx, urn)
			if err != nil {
				log.Warn().Err(err).
					Stringer("mentioned_user", urn).
					Msg("Failed to get user info for mention")
				continue // Skip this mention
			}
			userInfo.Name = string(charArr[br.Start+1 : br.End()])
			mentions[userInfo.MXID] = struct{}{}
			br.Value = Mention{userInfo, networkid.UserID(urn.ID())}
		case a.AttributeKind.Hyperlink != nil:
			br.Value = Style{Type: StyleHyperlink, URL: a.AttributeKind.Hyperlink.URL}
		case a.AttributeKind.Italic != nil:
			br.Value = Style{Type: StyleItalic}
		case a.AttributeKind.LineBreak != nil:
			br.Value = Style{Type: StyleLineBreak}
		case a.AttributeKind.List != nil:
			br.Value = Style{Type: StyleList, Ordered: a.AttributeKind.List.Ordered}
		case a.AttributeKind.ListItem != nil:
			br.Value = Style{Type: StyleListItem}
		case a.AttributeKind.Paragraph != nil:
			br.Value = Style{Type: StyleParagraph}
		case a.AttributeKind.Subscript != nil:
			br.Value = Style{Type: StyleSubscript}
		case a.AttributeKind.Superscript != nil:
			br.Value = Style{Type: StyleSuperscript}
		case a.AttributeKind.Underline != nil:
			br.Value = Style{Type: StyleUnderline}
		default:
			log.Warn().Any("kind", a.AttributeKind).Msg("Unhandled attribute")
		}
		lrt.Add(br)
	}

	content.Mentions.UserIDs = maps.Keys(mentions)
	content.FormattedBody = lrt.Format(charArr, formatContext{})
	content.Format = event.FormatHTML
	return content, nil
}

func attributeKindName(kind linkedingo.AttributeKind) string {
	switch {
	case kind.Bold != nil:
		return "bold"
	case kind.Entity != nil:
		return "entity"
	case kind.Hyperlink != nil:
		return "hyperlink"
	case kind.Italic != nil:
		return "italic"
	case kind.LineBreak != nil:
		return "lineBreak"
	case kind.List != nil:
		return "list"
	case kind.ListItem != nil:
		return "listItem"
	case kind.Paragraph != nil:
		return "paragraph"
	case kind.Subscript != nil:
		return "subscript"
	case kind.Superscript != nil:
		return "superscript"
	case kind.Underline != nil:
		return "underline"
	default:
		return "unknown"
	}
}
