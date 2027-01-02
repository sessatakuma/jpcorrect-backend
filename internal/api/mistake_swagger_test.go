package api

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/swaggo/swag"
)

// TestLegacyMistakeSwaggerSchemaOmitsV12Fields pins that the generated Swagger
// document describes the legacy /v1/mistakes contract: the request and
// response schemas must not offer the four v1.2 columns that these routes
// reject or hide.
func TestLegacyMistakeSwaggerSchemaOmitsV12Fields(t *testing.T) {
	docJSON, err := swag.ReadDoc()
	require.NoError(t, err)

	var doc struct {
		Paths map[string]map[string]struct {
			Parameters []struct {
				In     string `json:"in"`
				Schema struct {
					Ref string `json:"$ref"`
				} `json:"schema"`
			} `json:"parameters"`
			Responses map[string]struct {
				Schema struct {
					Ref   string `json:"$ref"`
					Items *struct {
						Ref string `json:"$ref"`
					} `json:"items"`
				} `json:"schema"`
			} `json:"responses"`
		} `json:"paths"`
		Definitions map[string]struct {
			Properties map[string]json.RawMessage `json:"properties"`
		} `json:"definitions"`
	}
	require.NoError(t, json.Unmarshal([]byte(docJSON), &doc))

	const (
		requestRef  = "#/definitions/internal_api.LegacyMistakeRequest"
		responseRef = "#/definitions/internal_api.LegacyMistakeResponse"
	)

	assertBodyParam := func(t *testing.T, path, method string) {
		t.Helper()
		op, ok := doc.Paths[path][method]
		require.True(t, ok, "missing Swagger operation %s %s", method, path)
		found := false
		for _, param := range op.Parameters {
			if param.In != "body" {
				continue
			}
			found = true
			assert.Equal(t, requestRef, param.Schema.Ref)
		}
		assert.True(t, found, "%s %s must document a body parameter", method, path)
	}

	assertObjectResponse := func(t *testing.T, path, method, status string) {
		t.Helper()
		op, ok := doc.Paths[path][method]
		require.True(t, ok, "missing Swagger operation %s %s", method, path)
		response, ok := op.Responses[status]
		require.True(t, ok, "%s %s must document a %s response", method, path, status)
		assert.Equal(t, responseRef, response.Schema.Ref)
	}

	assertArrayResponse := func(t *testing.T, path, method, status string) {
		t.Helper()
		op, ok := doc.Paths[path][method]
		require.True(t, ok, "missing Swagger operation %s %s", method, path)
		response, ok := op.Responses[status]
		require.True(t, ok, "%s %s must document a %s response", method, path, status)
		require.NotNil(t, response.Schema.Items, "%s %s %s must be an array schema", method, path, status)
		assert.Equal(t, responseRef, response.Schema.Items.Ref)
	}

	assertBodyParam(t, "/v1/mistakes", "post")
	assertObjectResponse(t, "/v1/mistakes", "post", "201")
	assertBodyParam(t, "/v1/mistakes/{id}", "put")
	assertObjectResponse(t, "/v1/mistakes/{id}", "put", "200")
	assertObjectResponse(t, "/v1/mistakes/{id}", "get", "200")
	assertArrayResponse(t, "/v1/mistakes/event/{event_id}", "get", "200")
	assertArrayResponse(t, "/v1/mistakes/user/{user_id}", "get", "200")

	for _, schema := range []string{
		"internal_api.LegacyMistakeRequest",
		"internal_api.LegacyMistakeResponse",
	} {
		definition, ok := doc.Definitions[schema]
		require.True(t, ok, "missing Swagger definition %s", schema)
		for _, field := range legacyMistakeV12Fields {
			_, present := definition.Properties[field]
			assert.False(t, present, "%s must not document v1.2 field %q", schema, field)
		}
		for _, field := range []string{
			"mistake_id", "event_id", "user_id", "type", "origin_text", "fixed_text",
			"start_offset_sec", "end_offset_sec", "comment", "note", "created_at", "updated_at",
		} {
			_, present := definition.Properties[field]
			assert.True(t, present, "%s must document legacy field %q", schema, field)
		}
	}
}
