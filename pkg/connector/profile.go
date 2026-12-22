// mautrix-linkedin - A Matrix-LinkedIn puppeting bridge.
// Copyright (C) 2026 Eric Trenkel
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
	"errors"
	"fmt"
	"image"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"net/http"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

var _ bridgev2.ProfileUpdatingNetworkAPI = (*LinkedInClient)(nil)

const (
	// maxProfilePhotoSize is the largest profile photo LinkedIn's web editor accepts.
	maxProfilePhotoSize = 8 * 1024 * 1024
	// profileUpdateLimit changes per profileUpdateWindow keep a misbehaving client from
	// repeatedly rewriting the profile, which LinkedIn may treat as automation.
	profileUpdateLimit  = 5
	profileUpdateWindow = time.Hour
)

var (
	errProfileNameUnsupported = bridgev2.RespError(mautrix.MUnrecognized.WithMessage("Changing your name is not supported on LinkedIn").WithStatus(http.StatusBadRequest))
	errProfileUpdateThrottled = bridgev2.RespError(mautrix.MLimitExceeded.WithMessage("Too many profile changes. Try again later.").WithStatus(http.StatusBadRequest))
	errProfilePhotoTooLarge   = bridgev2.RespError(mautrix.MTooLarge.WithMessage("The picture is larger than LinkedIn's 8 MB limit"))
	errProfilePhotoFormat     = bridgev2.RespError(mautrix.MInvalidParam.WithMessage("The picture must be a JPEG, PNG or GIF image"))
)

// profilePhotoSetter is the part of linkedingo.Client that UpdateProfile uses.
type profilePhotoSetter interface {
	SetProfilePhoto(ctx context.Context, contentType string, data []byte) error
	RemoveProfilePhoto(ctx context.Context) error
}

// UpdateProfile changes the logged-in user's LinkedIn profile photo. Names are not changed:
// LinkedIn limits how often a member can change their name and may send a change to review.
func (l *LinkedInClient) UpdateProfile(ctx context.Context, params *bridgev2.ProfileUpdateParams) error {
	if params.Name != nil {
		return errProfileNameUnsupported
	}
	if params.Avatar == nil {
		return nil
	}
	if !l.allowProfileUpdate(time.Now()) {
		return errProfileUpdateThrottled
	}
	var data []byte
	if *params.Avatar != "" {
		var err error
		data, err = l.main.Bridge.Bot.DownloadMedia(ctx, *params.Avatar, nil)
		if err != nil {
			return fmt.Errorf("failed to download avatar: %w", err)
		}
	}
	if err := setProfilePhoto(ctx, l.client, data); err != nil {
		return err
	}
	l.rememberRemoteAvatar(ctx, *params.Avatar)
	return nil
}

// setProfilePhoto sets data as the profile photo, or removes the photo when data is empty.
func setProfilePhoto(ctx context.Context, client profilePhotoSetter, data []byte) error {
	var err error
	if len(data) == 0 {
		err = client.RemoveProfilePhoto(ctx)
	} else {
		contentType, prepared, prepErr := prepareProfilePhoto(data)
		if prepErr != nil {
			return prepErr
		}
		err = client.SetProfilePhoto(ctx, contentType, prepared)
	}
	if err != nil {
		return wrapProfileError(err)
	}
	return nil
}

// prepareProfilePhoto checks the image and returns it in a form LinkedIn takes for a profile
// photo: JPEG and PNG images that are already square are sent as they are, anything else is
// cropped to a centred square and re-encoded as JPEG.
func prepareProfilePhoto(data []byte) (string, []byte, error) {
	if len(data) > maxProfilePhotoSize {
		return "", nil, errProfilePhotoTooLarge
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return "", nil, errProfilePhotoFormat
	}
	if cfg.Width == cfg.Height && (format == "jpeg" || format == "png") {
		return "image/" + format, data, nil
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return "", nil, errProfilePhotoFormat
	}
	bounds := img.Bounds()
	side := min(bounds.Dx(), bounds.Dy())
	origin := image.Pt(bounds.Min.X+(bounds.Dx()-side)/2, bounds.Min.Y+(bounds.Dy()-side)/2)
	square := image.NewRGBA(image.Rect(0, 0, side, side))
	draw.Draw(square, square.Bounds(), img, origin, draw.Src)
	var buf bytes.Buffer
	if err = jpeg.Encode(&buf, square, &jpeg.Options{Quality: 92}); err != nil {
		return "", nil, fmt.Errorf("failed to encode profile photo: %w", err)
	}
	if buf.Len() > maxProfilePhotoSize {
		return "", nil, errProfilePhotoTooLarge
	}
	return "image/jpeg", buf.Bytes(), nil
}

func wrapProfileError(err error) error {
	switch status := responseStatusCode(err); status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		mapped := bridgev2.RespError(mautrix.MInvalidParam.WithMessage("LinkedIn rejected the picture"))
		return fmt.Errorf("%w: %w", mapped.WithInternalError(err), err)
	default:
		if errors.Is(err, linkedingo.ErrNoProfileURN) {
			return bridgev2.RespError(mautrix.MUnknown.WithMessage("Your LinkedIn profile is unknown. Log in again.")).WithInternalError(err)
		}
		return wrapLinkedInRespError(err)
	}
}

// allowProfileUpdate records a profile change at now and reports whether it is within the limit.
func (l *LinkedInClient) allowProfileUpdate(now time.Time) bool {
	l.profileUpdateLock.Lock()
	defer l.profileUpdateLock.Unlock()
	kept := l.profileUpdates[:0]
	for _, ts := range l.profileUpdates {
		if now.Sub(ts) < profileUpdateWindow {
			kept = append(kept, ts)
		}
	}
	l.profileUpdates = kept
	if len(kept) >= profileUpdateLimit {
		return false
	}
	l.profileUpdates = append(l.profileUpdates, now)
	return true
}

// rememberRemoteAvatar shows the new picture in the login's remote profile right away, instead
// of when the user's own participant next comes through in a conversation.
func (l *LinkedInClient) rememberRemoteAvatar(ctx context.Context, avatar id.ContentURIString) {
	l.remoteProfileLock.Lock()
	defer l.remoteProfileLock.Unlock()
	if l.userLogin.RemoteProfile.Avatar == avatar {
		return
	}
	l.userLogin.RemoteProfile.Avatar = avatar
	if err := l.userLogin.Save(ctx); err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to save remote profile after avatar change")
	}
	if l.userLogin.BridgeState.GetPrevUnsent().StateEvent == status.StateConnected {
		l.userLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
	}
}
