package api

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/swaggo/swag"
)

// TestMistakeSwaggerDocumentsAdminDomainSchema pins that the generated Swagger
// document describes the raw /v1/mistakes management routes with the full
// domain.Mistake schema, the four v1.2 columns, and the admin gate's 401/403
// responses.
func TestMistakeSwaggerDocumentsAdminDomainSchema(t *testing.T) {
	docJSON, err := swag.ReadDoc()
	require.NoError(t, err)

	type swaggerResponse struct {
		Schema struct {
			Ref   string `json:"$ref"`
			Items *struct {
				Ref string `json:"$ref"`
			} `json:"items"`
		} `json:"schema"`
	}
	type swaggerOperation struct {
		Parameters []struct {
			In     string `json:"in"`
			Schema struct {
				Ref string `json:"$ref"`
			} `json:"schema"`
		} `json:"parameters"`
		Responses map[string]swaggerResponse `json:"responses"`
	}
	var doc struct {
		Paths       map[string]map[string]swaggerOperation `json:"paths"`
		Definitions map[string]struct {
			Properties map[string]json.RawMessage `json:"properties"`
		} `json:"definitions"`
	}
	require.NoError(t, json.Unmarshal([]byte(docJSON), &doc))

	const (
		domainRef   = "#/definitions/jpcorrect-backend_internal_domain.Mistake"
		errorResRef = "#/definitions/internal_api.ErrorResponse"
	)

	operation := func(t *testing.T, path, method string) swaggerOperation {
		t.Helper()
		op, ok := doc.Paths[path][method]
		require.True(t, ok, "missing Swagger operation %s %s", method, path)
		return op
	}

	assertBodyParam := func(t *testing.T, path, method string) {
		t.Helper()
		op := operation(t, path, method)
		found := false
		for _, param := range op.Parameters {
			if param.In != "body" {
				continue
			}
			found = true
			assert.Equal(t, domainRef, param.Schema.Ref)
		}
		assert.True(t, found, "%s %s must document a body parameter", method, path)
	}

	assertObjectResponse := func(t *testing.T, path, method, status string) {
		t.Helper()
		op := operation(t, path, method)
		response, ok := op.Responses[status]
		require.True(t, ok, "%s %s must document a %s response", method, path, status)
		assert.Equal(t, domainRef, response.Schema.Ref)
	}

	assertArrayResponse := func(t *testing.T, path, method, status string) {
		t.Helper()
		op := operation(t, path, method)
		response, ok := op.Responses[status]
		require.True(t, ok, "%s %s must document a %s response", method, path, status)
		require.NotNil(t, response.Schema.Items, "%s %s %s must be an array schema", method, path, status)
		assert.Equal(t, domainRef, response.Schema.Items.Ref)
	}

	assertAdminGateResponses := func(t *testing.T, path, method string) {
		t.Helper()
		op := operation(t, path, method)
		for _, status := range []string{"401", "403"} {
			response, ok := op.Responses[status]
			require.True(t, ok, "%s %s must document a %s response", method, path, status)
			assert.Equal(t, errorResRef, response.Schema.Ref)
		}
	}

	assertBodyParam(t, "/v1/mistakes", "post")
	assertObjectResponse(t, "/v1/mistakes", "post", "201")
	assertAdminGateResponses(t, "/v1/mistakes", "post")

	assertBodyParam(t, "/v1/mistakes/{id}", "put")
	assertObjectResponse(t, "/v1/mistakes/{id}", "put", "200")
	assertAdminGateResponses(t, "/v1/mistakes/{id}", "put")

	assertObjectResponse(t, "/v1/mistakes/{id}", "get", "200")
	assertAdminGateResponses(t, "/v1/mistakes/{id}", "get")
	assertAdminGateResponses(t, "/v1/mistakes/{id}", "delete")

	assertArrayResponse(t, "/v1/mistakes/event/{event_id}", "get", "200")
	assertAdminGateResponses(t, "/v1/mistakes/event/{event_id}", "get")

	assertArrayResponse(t, "/v1/mistakes/user/{user_id}", "get", "200")
	assertAdminGateResponses(t, "/v1/mistakes/user/{user_id}", "get")

	definition, ok := doc.Definitions["jpcorrect-backend_internal_domain.Mistake"]
	require.True(t, ok, "missing Swagger definition jpcorrect-backend_internal_domain.Mistake")
	for _, field := range []string{
		"confidence", "latest_correction_text", "latest_correction_source", "interacted_at",
	} {
		_, present := definition.Properties[field]
		assert.True(t, present, "domain.Mistake must document v1.2 field %q", field)
	}
	for _, field := range []string{
		"mistake_id", "event_id", "user_id", "type", "origin_text", "fixed_text",
		"start_offset_sec", "end_offset_sec", "comment", "note", "created_at", "updated_at",
	} {
		_, present := definition.Properties[field]
		assert.True(t, present, "domain.Mistake must document field %q", field)
	}

	for _, schema := range []string{
		"internal_api.LegacyMistakeRequest",
		"internal_api.LegacyMistakeResponse",
	} {
		_, present := doc.Definitions[schema]
		assert.False(t, present, "%s must no longer be generated", schema)
	}
}
