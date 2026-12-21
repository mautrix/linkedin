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
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type profileRequest struct {
	method string
	url    string
	header http.Header
	body   []byte
}

// fakeProfileClient answers like LinkedIn's media upload, versionTag and
// normProfiles endpoints, recording every request.
func fakeProfileClient(t *testing.T, patchStatus int) (*Client, *[]profileRequest) {
	t.Helper()
	jar, err := NewJarFromCookieHeader(`li_at=token; JSESSIONID="ajax:123"`)
	require.NoError(t, err)
	cli := NewClient(context.Background(), NewURN("urn:li:fsd_profile:ACoAAself"), jar, "", "", "", Handlers{})
	var requests []profileRequest
	uploads := 0
	cli.http.Transport = loginRoundTripper(func(req *http.Request) (*http.Response, error) {
		var body []byte
		if req.Body != nil {
			body, _ = io.ReadAll(req.Body)
		}
		requests = append(requests, profileRequest{req.Method, req.URL.String(), req.Header.Clone(), body})
		respond := func(status int, body string) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		}
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/voyager/api/voyagerMediaUploadMetadata":
			uploads++
			return respond(http.StatusOK, `{"data":{"value":{"urn":"urn:li:digitalmediaAsset:asset`+string(rune('0'+uploads))+`","singleUploadUrl":"https://upload.example.invalid/put/`+string(rune('0'+uploads))+`","singleUploadHeaders":{"x-upload-key":"k"}}},"included":[]}`)
		case req.Method == http.MethodPut && req.URL.Host == "upload.example.invalid":
			return respond(http.StatusCreated, "")
		case req.Method == http.MethodGet && req.URL.Path == "/voyager/api/identity/profiles/ACoAAself/versionTag":
			return respond(http.StatusOK, `{"versionTag":"1234567"}`)
		case req.Method == http.MethodPost && req.URL.Path == "/voyager/api/identity/normProfiles/ACoAAself":
			if patchStatus >= 400 {
				return respond(patchStatus, `{"status":`+strconv.Itoa(patchStatus)+`,"code":"INVALID_IMAGE"}`)
			}
			return respond(patchStatus, "")
		}
		t.Errorf("unexpected request %s %s", req.Method, req.URL)
		return respond(http.StatusNotFound, "")
	})
	return cli, &requests
}

func TestSetProfilePhotoRequestShape(t *testing.T) {
	cli, requests := fakeProfileClient(t, http.StatusAccepted)
	image := []byte("\xff\xd8\xff fake jpeg")
	require.NoError(t, cli.SetProfilePhoto(context.Background(), "image/jpeg", image))

	reqs := *requests
	require.Len(t, reqs, 6)

	for i, uploadType := range []MediaUploadType{MediaUploadTypeProfileOriginalPhoto, MediaUploadTypeProfileDisplayPhoto} {
		meta := reqs[i*2]
		assert.Equal(t, "https://www.linkedin.com/voyager/api/voyagerMediaUploadMetadata?action=upload", meta.url)
		assert.Equal(t, "ajax:123", meta.header.Get("csrf-token"))
		var payload map[string]any
		require.NoError(t, json.Unmarshal(meta.body, &payload))
		assert.Equal(t, string(uploadType), payload["mediaUploadType"])
		assert.EqualValues(t, len(image), payload["fileSize"])

		put := reqs[i*2+1]
		assert.Equal(t, http.MethodPut, put.method)
		assert.Equal(t, "STILLIMAGE", put.header.Get("media-type-family"))
		assert.Equal(t, "image/jpeg", put.header.Get("content-type"))
		assert.Equal(t, "k", put.header.Get("x-upload-key"))
		assert.Equal(t, image, put.body)
	}

	assert.Equal(t, http.MethodGet, reqs[4].method)

	patch := reqs[5]
	assert.Equal(t, "https://www.linkedin.com/voyager/api/identity/normProfiles/ACoAAself?versionTag=1234567", patch.url)
	assert.Equal(t, "PARTIAL_UPDATE", patch.header.Get("X-RestLi-Method"))
	assert.True(t, strings.HasPrefix(patch.header.Get("X-LI-Page-Instance"), "urn:li:page:d_flagship3_profile_self_edit_top_card;"))
	assert.Equal(t, "ajax:123", patch.header.Get("csrf-token"))
	assert.JSONEq(t, `{"patch":{"profilePicture":{"$set":{
		"originalImage":"urn:li:digitalmediaAsset:asset1",
		"displayImage":"urn:li:digitalmediaAsset:asset2"}}}}`, string(patch.body))
}

func TestRemoveProfilePhotoRequestShape(t *testing.T) {
	cli, requests := fakeProfileClient(t, http.StatusAccepted)
	require.NoError(t, cli.RemoveProfilePhoto(context.Background()))
	reqs := *requests
	require.Len(t, reqs, 2)
	assert.Equal(t, http.MethodGet, reqs[0].method)
	assert.JSONEq(t, `{"patch":{"$delete":["profilePicture"]}}`, string(reqs[1].body))
}

func TestSetProfilePhotoReturnsResponseError(t *testing.T) {
	cli, _ := fakeProfileClient(t, http.StatusUnprocessableEntity)
	err := cli.SetProfilePhoto(context.Background(), "image/png", []byte("\x89PNG"))
	var respErr *ResponseError
	require.True(t, errors.As(err, &respErr), "got %v", err)
	assert.Equal(t, http.StatusUnprocessableEntity, respErr.StatusCode)
	assert.Equal(t, "INVALID_IMAGE", respErr.Code)
}

func TestProfileVersionTagReadsNormalizedResponse(t *testing.T) {
	cli, _ := fakeProfileClient(t, http.StatusAccepted)
	cli.http.Transport = loginRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"data":{"versionTag":"42"},"included":[]}`)), Request: req}, nil
	})
	tag, err := cli.getProfileVersionTag(context.Background(), "ACoAAself")
	require.NoError(t, err)
	assert.Equal(t, "42", tag)
}

func TestSetProfilePhotoWithoutProfileURN(t *testing.T) {
	cli, requests := fakeProfileClient(t, http.StatusAccepted)
	cli.userEntityURN = URN{}
	assert.ErrorIs(t, cli.SetProfilePhoto(context.Background(), "image/jpeg", []byte("x")), ErrNoProfileURN)
	assert.Empty(t, *requests)
}
