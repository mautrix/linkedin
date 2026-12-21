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

package linkedingo

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"go.mau.fi/util/random"
)

// Profile photos go through the older media upload endpoint, which takes the
// PROFILE_* upload types, and are applied with a Rest.li partial update of
// the user's normalized profile. The profile write needs the profile's
// current versionTag.
const (
	MediaUploadTypeProfileOriginalPhoto MediaUploadType = "PROFILE_ORIGINAL_PHOTO"
	MediaUploadTypeProfileDisplayPhoto  MediaUploadType = "PROFILE_DISPLAY_PHOTO"

	profileSelfEditPageKey = "urn:li:page:d_flagship3_profile_self_edit_top_card"
)

// ErrNoProfileURN is returned when the client does not know which profile
// is its own.
var ErrNoProfileURN = errors.New("own profile URN is unknown")

type profileVersionTagResponse struct {
	VersionTag string `json:"versionTag"`
	Data       *struct {
		VersionTag string `json:"versionTag"`
	} `json:"data,omitempty"`
}

// profilePicturePatch is the Rest.li partial update that points the profile
// at newly uploaded images.
type profilePicturePatch struct {
	Patch struct {
		ProfilePicture struct {
			Set profilePictureImages `json:"$set"`
		} `json:"profilePicture"`
	} `json:"patch"`
}

type profilePictureImages struct {
	OriginalImage URN `json:"originalImage"`
	DisplayImage  URN `json:"displayImage"`
}

// profilePictureDelete is the Rest.li partial update that removes the
// profile picture.
type profilePictureDelete struct {
	Patch struct {
		Delete []string `json:"$delete"`
	} `json:"patch"`
}

func (c *Client) ownProfileID() (string, error) {
	id := c.userEntityURN.ID()
	if id == "" {
		return "", ErrNoProfileURN
	}
	return id, nil
}

// profileEditPageInstance is the page instance header LinkedIn's own profile
// editor sends with profile writes.
func profileEditPageInstance() string {
	return profileSelfEditPageKey + ";" + base64.StdEncoding.EncodeToString(random.Bytes(16))
}

func (c *Client) getProfileVersionTag(ctx context.Context, profileID string) (string, error) {
	var resp profileVersionTagResponse
	_, err := c.newAuthedRequest(http.MethodGet, linkedInVoyagerIdentityProfilesURL+"/"+profileID+"/versionTag").
		WithCSRF().
		WithXLIHeaders().
		WithHeader("accept", contentTypeJSON).
		Do(ctx, &resp)
	if err != nil {
		return "", fmt.Errorf("failed to get profile version tag: %w", err)
	}
	tag := resp.VersionTag
	if tag == "" && resp.Data != nil {
		tag = resp.Data.VersionTag
	}
	if tag == "" {
		return "", errors.New("profile version tag missing from response")
	}
	return tag, nil
}

// uploadProfileImage uploads one variant of a profile photo and returns its
// digital media asset URN.
func (c *Client) uploadProfileImage(ctx context.Context, uploadType MediaUploadType, contentType string, data []byte) (URN, error) {
	var uploadMetadata UploadMediaMetadataResponse
	_, err := c.newAuthedRequest(http.MethodPost, linkedInVoyagerProfileMediaUploadMetadataURL).
		WithQueryParam("action", "upload").
		WithCSRF().
		WithXLIHeaders().
		WithHeader("accept", contentTypeJSONLinkedInNormalized).
		WithContentType(contentTypeJSONPlaintextUTF8).
		WithJSONPayload(UploadMediaMetadataPayload{
			MediaUploadType: uploadType,
			FileSize:        len(data),
			Filename:        "profile-photo",
		}).
		Do(ctx, &uploadMetadata)
	if err != nil {
		return URN{}, fmt.Errorf("failed to request %s upload: %w", uploadType, err)
	}
	meta := uploadMetadata.Data.Value
	if meta.SingleUploadURL == "" || meta.URN.ID() == "" {
		return URN{}, fmt.Errorf("upload metadata for %s has no single upload URL", uploadType)
	}

	req := c.newAuthedRequest(http.MethodPut, meta.SingleUploadURL).
		WithCSRF().
		WithoutSessionCheck().
		WithHeader("media-type-family", "STILLIMAGE").
		WithHeader("content-length", strconv.Itoa(len(data))).
		WithContentType(contentType).
		WithBody(bytes.NewReader(data))
	for key, value := range meta.SingleUploadHeaders {
		req = req.WithHeader(key, value)
	}
	if _, err = req.Do(ctx, nil); err != nil {
		return URN{}, fmt.Errorf("failed to upload %s: %w", uploadType, err)
	}
	return meta.URN, nil
}

func (c *Client) patchOwnProfile(ctx context.Context, profileID string, patch any) error {
	versionTag, err := c.getProfileVersionTag(ctx, profileID)
	if err != nil {
		return err
	}
	_, err = c.newAuthedRequest(http.MethodPost, linkedInVoyagerIdentityNormProfilesURL+"/"+profileID).
		WithQueryParam("versionTag", versionTag).
		WithCSRF().
		WithXLIHeaders().
		WithHeader("Referer", linkedInOwnProfileURL).
		WithHeader("X-LI-Page-Instance", profileEditPageInstance()).
		WithHeader("X-RestLi-Method", "PARTIAL_UPDATE").
		WithHeader("accept", contentTypeJSONLinkedInNormalized).
		WithContentType(contentTypeJSONPlaintextUTF8).
		WithJSONPayload(patch).
		Do(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to update profile: %w", err)
	}
	return nil
}

// SetProfilePhoto makes data (a JPEG or PNG image) the logged-in user's
// profile photo. The same image is uploaded as both the original and the
// display variant; LinkedIn crops and scales the display variant itself.
func (c *Client) SetProfilePhoto(ctx context.Context, contentType string, data []byte) error {
	profileID, err := c.ownProfileID()
	if err != nil {
		return err
	}
	original, err := c.uploadProfileImage(ctx, MediaUploadTypeProfileOriginalPhoto, contentType, data)
	if err != nil {
		return err
	}
	display, err := c.uploadProfileImage(ctx, MediaUploadTypeProfileDisplayPhoto, contentType, data)
	if err != nil {
		return err
	}
	var patch profilePicturePatch
	patch.Patch.ProfilePicture.Set = profilePictureImages{OriginalImage: original, DisplayImage: display}
	return c.patchOwnProfile(ctx, profileID, &patch)
}

// RemoveProfilePhoto removes the logged-in user's profile photo.
func (c *Client) RemoveProfilePhoto(ctx context.Context) error {
	profileID, err := c.ownProfileID()
	if err != nil {
		return err
	}
	var patch profilePictureDelete
	patch.Patch.Delete = []string{"profilePicture"}
	return c.patchOwnProfile(ctx, profileID, &patch)
}
