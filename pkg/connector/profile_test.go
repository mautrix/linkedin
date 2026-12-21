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
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"

	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

type fakePhotoSetter struct {
	contentType string
	data        []byte
	removed     bool
	err         error
}

func (f *fakePhotoSetter) SetProfilePhoto(_ context.Context, contentType string, data []byte) error {
	f.contentType, f.data = contentType, data
	return f.err
}

func (f *fakePhotoSetter) RemoveProfilePhoto(context.Context) error {
	f.removed = true
	return f.err
}

func testImage(t *testing.T, w, h int, encode func(*bytes.Buffer, image.Image) error) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := range w {
		for y := range h {
			img.Set(x, y, color.RGBA{uint8(x), uint8(y), 0x80, 0xff})
		}
	}
	var buf bytes.Buffer
	require.NoError(t, encode(&buf, img))
	return buf.Bytes()
}

func encodePNG(buf *bytes.Buffer, img image.Image) error { return png.Encode(buf, img) }
func encodeJPEG(buf *bytes.Buffer, img image.Image) error {
	return jpeg.Encode(buf, img, nil)
}

func TestUpdateProfileRefusesName(t *testing.T) {
	l := &LinkedInClient{}
	err := l.UpdateProfile(context.Background(), &bridgev2.ProfileUpdateParams{Name: ptr.Ptr("Alice")})
	assert.ErrorIs(t, err, mautrix.MUnrecognized)
}

func TestCapabilitiesAdvertiseProfileUpdate(t *testing.T) {
	assert.True(t, (&LinkedInConnector{}).GetCapabilities().Provisioning.ProfileUpdate)
}

func TestSetProfilePhotoKeepsSquareImages(t *testing.T) {
	for name, tc := range map[string]struct {
		data        []byte
		contentType string
	}{
		"png":  {testImage(t, 64, 64, encodePNG), "image/png"},
		"jpeg": {testImage(t, 64, 64, encodeJPEG), "image/jpeg"},
	} {
		t.Run(name, func(t *testing.T) {
			setter := &fakePhotoSetter{}
			require.NoError(t, setProfilePhoto(context.Background(), setter, tc.data))
			assert.Equal(t, tc.contentType, setter.contentType)
			assert.Equal(t, tc.data, setter.data)
		})
	}
}

func TestSetProfilePhotoCropsToSquareJPEG(t *testing.T) {
	setter := &fakePhotoSetter{}
	require.NoError(t, setProfilePhoto(context.Background(), setter, testImage(t, 120, 80, encodePNG)))
	assert.Equal(t, "image/jpeg", setter.contentType)
	cfg, format, err := image.DecodeConfig(bytes.NewReader(setter.data))
	require.NoError(t, err)
	assert.Equal(t, "jpeg", format)
	assert.Equal(t, 80, cfg.Width)
	assert.Equal(t, 80, cfg.Height)
}

func TestSetProfilePhotoRejectsBadInput(t *testing.T) {
	setter := &fakePhotoSetter{}
	assert.ErrorIs(t, setProfilePhoto(context.Background(), setter, []byte("not an image")), mautrix.MInvalidParam)
	assert.ErrorIs(t, setProfilePhoto(context.Background(), setter, make([]byte, maxProfilePhotoSize+1)), mautrix.MTooLarge)
	assert.Nil(t, setter.data)
}

func TestSetProfilePhotoEmptyRemoves(t *testing.T) {
	setter := &fakePhotoSetter{}
	require.NoError(t, setProfilePhoto(context.Background(), setter, nil))
	assert.True(t, setter.removed)
}

func TestSetProfilePhotoMapsLinkedInErrors(t *testing.T) {
	data := testImage(t, 16, 16, encodePNG)
	for status, want := range map[int]error{
		http.StatusUnprocessableEntity: mautrix.MInvalidParam,
		http.StatusTooManyRequests:     mautrix.MLimitExceeded,
		http.StatusForbidden:           mautrix.MForbidden,
	} {
		respErr := &linkedingo.ResponseError{StatusCode: status}
		err := setProfilePhoto(context.Background(), &fakePhotoSetter{err: respErr}, data)
		assert.ErrorIs(t, err, want, "status %d", status)
		var got *linkedingo.ResponseError
		assert.True(t, errors.As(err, &got), "status %d keeps the original error", status)
	}
}

func TestAllowProfileUpdateThrottles(t *testing.T) {
	l := &LinkedInClient{}
	now := time.Now()
	for i := range profileUpdateLimit {
		assert.True(t, l.allowProfileUpdate(now.Add(time.Duration(i)*time.Second)))
	}
	assert.False(t, l.allowProfileUpdate(now.Add(time.Minute)))
	assert.True(t, l.allowProfileUpdate(now.Add(profileUpdateWindow+time.Minute)))
}
