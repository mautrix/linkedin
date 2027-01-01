package linkedingo

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/rs/zerolog"
	"go.mau.fi/util/shape"
)

const searchProfileType = "com.linkedin.voyager.dash.identity.profile.Profile"

type SearchResult struct {
	ProfileURN     URN
	FirstName      string
	LastName       string
	ProfilePicture *VectorImage
}

type searchResponse struct {
	Included []searchProfile `json:"included,omitempty"`
}

type searchProfile struct {
	Type           string                `json:"$type,omitempty"`
	EntityURN      URN                   `json:"entityUrn,omitempty"`
	FirstName      string                `json:"firstName,omitempty"`
	LastName       string                `json:"lastName,omitempty"`
	ProfilePicture *searchProfilePicture `json:"profilePicture,omitempty"`
}

type searchProfilePicture struct {
	DisplayImageReferenceResolutionResult struct {
		VectorImage *VectorImage `json:"vectorImage,omitempty"`
	} `json:"displayImageReferenceResolutionResult,omitempty"`
}

func (p *searchProfilePicture) vectorImage() *VectorImage {
	if p == nil {
		return nil
	}
	return p.DisplayImageReferenceResolutionResult.VectorImage
}

func (c *Client) Search(ctx context.Context, keywords string) ([]SearchResult, error) {
	log := zerolog.Ctx(ctx).With().Str("action", "linkedin_search").Str("keywords", keywords).Logger()

	var response searchResponse
	raw, _, err := c.newAuthedRequest(http.MethodGet, linkedInVoyagerGraphQLURL).
		WithCSRF().
		WithXLIHeaders().
		WithRawQuery(fmt.Sprintf(
			"includeWebMetadata=true&variables=(keyword:%s,types:List(CONNECTIONS,GROUP_THREADS,PEOPLE,COWORKERS))&queryId=%s",
			strings.ReplaceAll(url.QueryEscape(keywords), "+", "%20"), graphQLQueryIDVoyagerMessagingTypeahead,
		)).
		WithHeader("accept", contentTypeJSONLinkedInNormalized).
		doJSON(ctx, &response)
	if err != nil {
		return nil, err
	}

	results := []SearchResult{}
	skippedTypes := map[string]int{}
	for _, inc := range response.Included {
		if inc.Type != searchProfileType {
			skippedTypes[inc.Type]++
			continue
		}
		results = append(results, SearchResult{
			ProfileURN:     inc.EntityURN,
			FirstName:      inc.FirstName,
			LastName:       inc.LastName,
			ProfilePicture: inc.ProfilePicture.vectorImage(),
		})
	}

	log.Debug().
		Int("included_count", len(response.Included)).
		Int("result_count", len(results)).
		Interface("skipped_types", skippedTypes).
		Msg("Parsed LinkedIn search results")
	if len(results) == 0 {
		log.Debug().
			Strs("response_shape", shape.JSON(raw, 4)).
			Msg("LinkedIn search returned no usable results")
	}

	return results, nil
}
