package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"jpcorrect-backend/internal/domain"
	"jpcorrect-backend/internal/repository"
	"jpcorrect-backend/internal/testutil"
)

// newMistakeTestEnv wires the legacy mistake handlers to a real PostgreSQL
// schema so the regression tests observe both HTTP responses and persisted rows.
func newMistakeTestEnv(t *testing.T) (*gin.Engine, *gorm.DB) {
	t.Helper()

	db := testutil.NewPostgresDB(t)
	api := &API{db: db, mistakeRepo: repository.NewGormMistakeRepository(db)}
	router := gin.New()
	router.POST("/v1/mistakes", api.MistakeCreateHandler)
	router.GET("/v1/mistakes/:id", api.MistakeGetHandler)
	router.PUT("/v1/mistakes/:id", api.MistakeUpdateHandler)
	router.GET("/v1/mistakes/event/:event_id", api.MistakeGetByEventHandler)
	router.GET("/v1/mistakes/user/:user_id", api.MistakeGetByUserHandler)
	return router, db
}

func serveMistakeRequest(t *testing.T, router *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func newMistakeParents(t *testing.T, db *gorm.DB) (eventID, userID uuid.UUID) {
	t.Helper()

	ctx := context.Background()
	user := domain.User{
		ID:    uuid.New(),
		Email: fmt.Sprintf("mistake-api-%s@example.com", uuid.NewString()),
		Name:  "Mistake Owner",
	}
	require.NoError(t, db.WithContext(ctx).Create(&user).Error)

	activityID := newPracticeActivity(t, db, 1)
	event := newPracticeEvent(t, db, activityID, domain.EventKindPractice, "mistake event")
	return event.ID, user.ID
}

func newMistakeFixture(t *testing.T, db *gorm.DB) domain.Mistake {
	t.Helper()

	eventID, userID := newMistakeParents(t, db)
	latest := "chatbot correction"
	interactedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	mistake := domain.Mistake{
		ID:                     uuid.New(),
		EventID:                eventID,
		UserID:                 userID,
		Type:                   domain.MistakeTypeGrammar,
		OriginText:             "original origin",
		FixedText:              "original fixed",
		Confidence:             domain.MistakeConfidenceHigh,
		LatestCorrectionText:   &latest,
		LatestCorrectionSource: domain.MistakeCorrectionSourceChatbot,
		InteractedAt:           &interactedAt,
	}
	require.NoError(t, db.WithContext(context.Background()).Create(&mistake).Error)
	return mistake
}

func reloadMistake(t *testing.T, db *gorm.DB, id uuid.UUID) domain.Mistake {
	t.Helper()

	var mistake domain.Mistake
	require.NoError(t, db.WithContext(context.Background()).First(&mistake, "id = ?", id).Error)
	return mistake
}

// assertLegacyMistakeResponseOmitsV12 checks every JSON object in the response
// (single object or array) for the four v1.2 columns that the legacy routes must
// never expose.
func assertLegacyMistakeResponseOmitsV12(t *testing.T, body []byte) {
	t.Helper()

	var decoded any
	require.NoError(t, json.Unmarshal(body, &decoded))

	checkObject := func(object map[string]any) {
		for _, field := range legacyMistakeV12Fields {
			_, present := object[field]
			assert.False(t, present, "legacy mistake response must not contain %q: %s", field, body)
		}
	}

	switch value := decoded.(type) {
	case map[string]any:
		checkObject(value)
	case []any:
		require.NotEmpty(t, value)
		for _, item := range value {
			object, ok := item.(map[string]any)
			require.True(t, ok, "expected a JSON object in the mistake list")
			checkObject(object)
		}
	default:
		t.Fatalf("expected a JSON object or array, got %T", decoded)
	}
}

func assertStoredV12FieldsEqual(t *testing.T, want, got domain.Mistake) {
	t.Helper()

	assert.Equal(t, want.Confidence, got.Confidence)
	assert.Equal(t, want.LatestCorrectionSource, got.LatestCorrectionSource)
	if want.LatestCorrectionText == nil {
		assert.Nil(t, got.LatestCorrectionText)
	} else {
		require.NotNil(t, got.LatestCorrectionText)
		assert.Equal(t, *want.LatestCorrectionText, *got.LatestCorrectionText)
	}
	if want.InteractedAt == nil {
		assert.Nil(t, got.InteractedAt)
	} else {
		require.NotNil(t, got.InteractedAt)
		assert.True(t, want.InteractedAt.Equal(*got.InteractedAt))
	}
}

// TestMistakeUpdatePreservesNewFieldsWhenOmitted pins spec §2.1: a legacy
// client that omits the v1.2 fields can still update the old columns, while
// confidence, the latest correction and interacted_at keep their stored values.
// The response itself stays on the pre-v1.2 contract.
func TestMistakeUpdatePreservesNewFieldsWhenOmitted(t *testing.T) {
	router, db := newMistakeTestEnv(t)
	existing := newMistakeFixture(t, db)

	body := fmt.Sprintf(
		`{"event_id":"%s","user_id":"%s","type":"vocab","origin_text":"updated origin","fixed_text":"updated fixed","start_offset_sec":1.5,"end_offset_sec":2.5,"comment":"c","note":"n"}`,
		existing.EventID, existing.UserID)
	rec := serveMistakeRequest(t, router, http.MethodPut, "/v1/mistakes/"+existing.ID.String(), body)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assertLegacyMistakeResponseOmitsV12(t, rec.Body.Bytes())

	var updated legacyMistakeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &updated))
	assert.Equal(t, existing.ID, updated.ID)
	assert.Equal(t, domain.MistakeTypeVocab, updated.Type)
	assert.Equal(t, "updated origin", updated.OriginText)
	assert.Equal(t, "updated fixed", updated.FixedText)
	assert.Equal(t, 1.5, updated.StartOffsetSec)
	assert.Equal(t, 2.5, updated.EndOffsetSec)
	require.NotNil(t, updated.Comment)
	assert.Equal(t, "c", *updated.Comment)
	require.NotNil(t, updated.Note)
	assert.Equal(t, "n", *updated.Note)

	stored := reloadMistake(t, db, existing.ID)
	assert.Equal(t, domain.MistakeTypeVocab, stored.Type)
	assert.Equal(t, "updated origin", stored.OriginText)
	assert.Equal(t, "updated fixed", stored.FixedText)
	assertStoredV12FieldsEqual(t, existing, stored)
}

// TestMistakeLegacyRoutesRejectV12Fields pins that both legacy write routes
// reject any explicit v1.2 field instead of letting it leak through the old
// contract, while the stored row stays untouched.
func TestMistakeLegacyRoutesRejectV12Fields(t *testing.T) {
	router, db := newMistakeTestEnv(t)
	existing := newMistakeFixture(t, db)

	fieldValues := map[string]string{
		"confidence":               `"low"`,
		"latest_correction_text":   `"changed correction"`,
		"latest_correction_source": `"chatbot"`,
		"interacted_at":            `"2026-01-03T00:00:00Z"`,
	}

	for field, literal := range fieldValues {
		for _, variant := range []struct {
			name  string
			value string
		}{
			{name: "value", value: literal},
			{name: "null", value: "null"},
		} {
			t.Run("PUT "+field+" "+variant.name, func(t *testing.T) {
				body := fmt.Sprintf(
					`{"event_id":"%s","user_id":"%s","origin_text":"changed origin","fixed_text":"changed fixed","%s":%s}`,
					existing.EventID, existing.UserID, field, variant.value)

				rec := serveMistakeRequest(t, router, http.MethodPut, "/v1/mistakes/"+existing.ID.String(), body)

				require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				env := decodeEnvelope(t, rec)
				assert.Equal(t, "INVALID_REQUEST", env.Error.Code)

				stored := reloadMistake(t, db, existing.ID)
				assert.Equal(t, existing.OriginText, stored.OriginText, "a rejected update must not write any field")
				assert.Equal(t, existing.FixedText, stored.FixedText)
				assertStoredV12FieldsEqual(t, existing, stored)
			})

			t.Run("POST "+field+" "+variant.name, func(t *testing.T) {
				var before int64
				require.NoError(t, db.WithContext(context.Background()).Model(&domain.Mistake{}).Count(&before).Error)

				body := fmt.Sprintf(
					`{"event_id":"%s","user_id":"%s","origin_text":"new origin","fixed_text":"new fixed","%s":%s}`,
					existing.EventID, existing.UserID, field, variant.value)

				rec := serveMistakeRequest(t, router, http.MethodPost, "/v1/mistakes", body)

				require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				env := decodeEnvelope(t, rec)
				assert.Equal(t, "INVALID_REQUEST", env.Error.Code)

				var after int64
				require.NoError(t, db.WithContext(context.Background()).Model(&domain.Mistake{}).Count(&after).Error)
				assert.Equal(t, before, after, "a rejected create must not write a Mistake row")
			})
		}
	}

	t.Run("null body", func(t *testing.T) {
		rec := serveMistakeRequest(t, router, http.MethodPut, "/v1/mistakes/"+existing.ID.String(), `null`)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		env := decodeEnvelope(t, rec)
		assert.Equal(t, "INVALID_REQUEST", env.Error.Code)
	})
}

// TestMistakeCreateDefaultsV12FieldsWhenOmitted pins that a legacy create that
// omits the v1.2 columns uses the schema defaults and never echoes those
// columns in its response.
func TestMistakeCreateDefaultsV12FieldsWhenOmitted(t *testing.T) {
	router, db := newMistakeTestEnv(t)
	eventID, userID := newMistakeParents(t, db)

	body := fmt.Sprintf(
		`{"event_id":"%s","user_id":"%s","origin_text":"o","fixed_text":"f"}`, eventID, userID)
	rec := serveMistakeRequest(t, router, http.MethodPost, "/v1/mistakes", body)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assertLegacyMistakeResponseOmitsV12(t, rec.Body.Bytes())

	var created legacyMistakeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	assert.Equal(t, eventID, created.EventID)
	assert.Equal(t, userID, created.UserID)
	assert.Equal(t, "o", created.OriginText)
	assert.Equal(t, "f", created.FixedText)

	stored := reloadMistake(t, db, created.ID)
	assert.Equal(t, domain.MistakeConfidenceMedium, stored.Confidence)
	assert.Equal(t, domain.MistakeCorrectionSourceInitial, stored.LatestCorrectionSource)
	assert.Nil(t, stored.LatestCorrectionText)
	assert.Nil(t, stored.InteractedAt)
}

// TestMistakeInterleavedUpdatesPreserveV12Fields is the lost-update regression
// for legacy PUTs: the first PUT blocks reading its body (before it opens the
// transaction), the second PUT commits legacy-column changes, then the first
// finishes from the locked row. Both responses stay on the legacy contract and
// the stored v1.2 columns are never cleared or overwritten.
func TestMistakeInterleavedUpdatesPreserveV12Fields(t *testing.T) {
	router, db := newMistakeTestEnv(t)
	existing := newMistakeFixture(t, db)

	firstBody := fmt.Sprintf(
		`{"event_id":"%s","user_id":"%s","type":"vocab","origin_text":"first origin","fixed_text":"first fixed","start_offset_sec":1.5,"end_offset_sec":2.5,"comment":"first","note":"first"}`,
		existing.EventID, existing.UserID)
	req, blocked := newBlockingJSONRequest(http.MethodPut, "/v1/mistakes/"+existing.ID.String(), firstBody)

	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		firstDone <- rec
	}()

	select {
	case <-blocked.started:
	case <-time.After(5 * time.Second):
		close(blocked.release)
		t.Fatal("first PUT did not start reading its body")
	}

	secondBody := fmt.Sprintf(
		`{"event_id":"%s","user_id":"%s","type":"grammar","origin_text":"second origin","fixed_text":"second fixed"}`,
		existing.EventID, existing.UserID)
	secondRec := serveMistakeRequest(t, router, http.MethodPut, "/v1/mistakes/"+existing.ID.String(), secondBody)
	require.Equal(t, http.StatusOK, secondRec.Code, secondRec.Body.String())
	assertLegacyMistakeResponseOmitsV12(t, secondRec.Body.Bytes())

	close(blocked.release)
	var firstRec *httptest.ResponseRecorder
	select {
	case firstRec = <-firstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("first PUT did not complete after releasing its body")
	}
	require.Equal(t, http.StatusOK, firstRec.Code, firstRec.Body.String())
	assertLegacyMistakeResponseOmitsV12(t, firstRec.Body.Bytes())

	stored := reloadMistake(t, db, existing.ID)
	assert.Equal(t, domain.MistakeTypeVocab, stored.Type, "the first request's own fields must be applied")
	assert.Equal(t, "first origin", stored.OriginText)
	assert.Equal(t, "first fixed", stored.FixedText)
	assertStoredV12FieldsEqual(t, existing, stored)
}

// TestLegacyMistakeRoutesOmitV12Fields pins that all five legacy `/v1/mistakes`
// endpoints return the pre-v1.2 JSON shape, whether the payload is a single
// object, a list, a create response or an update response.
func TestLegacyMistakeRoutesOmitV12Fields(t *testing.T) {
	legacyKeys := []string{
		"mistake_id", "event_id", "user_id", "type", "origin_text", "fixed_text",
		"start_offset_sec", "end_offset_sec", "comment", "note", "created_at", "updated_at",
	}

	assertLegacyKeys := func(t *testing.T, body []byte) {
		t.Helper()
		var object map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &object))
		for _, key := range legacyKeys {
			_, ok := object[key]
			assert.True(t, ok, "legacy response is missing %q: %s", key, body)
		}
	}

	t.Run("get by id", func(t *testing.T) {
		router, db := newMistakeTestEnv(t)
		mistake := newMistakeFixture(t, db)

		rec := serveMistakeRequest(t, router, http.MethodGet, "/v1/mistakes/"+mistake.ID.String(), "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertLegacyMistakeResponseOmitsV12(t, rec.Body.Bytes())
		assertLegacyKeys(t, rec.Body.Bytes())
	})

	t.Run("get by event", func(t *testing.T) {
		router, db := newMistakeTestEnv(t)
		mistake := newMistakeFixture(t, db)

		rec := serveMistakeRequest(t, router, http.MethodGet,
			"/v1/mistakes/event/"+mistake.EventID.String(), "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertLegacyMistakeResponseOmitsV12(t, rec.Body.Bytes())

		var list []legacyMistakeResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
		require.Len(t, list, 1)
		assert.Equal(t, mistake.ID, list[0].ID)
		assert.Equal(t, "original origin", list[0].OriginText)
	})

	t.Run("get by user", func(t *testing.T) {
		router, db := newMistakeTestEnv(t)
		mistake := newMistakeFixture(t, db)

		rec := serveMistakeRequest(t, router, http.MethodGet,
			"/v1/mistakes/user/"+mistake.UserID.String(), "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertLegacyMistakeResponseOmitsV12(t, rec.Body.Bytes())

		var list []legacyMistakeResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
		require.Len(t, list, 1)
		assert.Equal(t, mistake.ID, list[0].ID)
	})

	t.Run("post", func(t *testing.T) {
		router, db := newMistakeTestEnv(t)
		eventID, userID := newMistakeParents(t, db)

		body := fmt.Sprintf(
			`{"event_id":"%s","user_id":"%s","type":"vocab","origin_text":"created origin","fixed_text":"created fixed"}`,
			eventID, userID)
		rec := serveMistakeRequest(t, router, http.MethodPost, "/v1/mistakes", body)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		assertLegacyMistakeResponseOmitsV12(t, rec.Body.Bytes())
		assertLegacyKeys(t, rec.Body.Bytes())
	})

	t.Run("put", func(t *testing.T) {
		router, db := newMistakeTestEnv(t)
		mistake := newMistakeFixture(t, db)

		body := fmt.Sprintf(
			`{"event_id":"%s","user_id":"%s","type":"vocab","origin_text":"updated origin","fixed_text":"updated fixed"}`,
			mistake.EventID, mistake.UserID)
		rec := serveMistakeRequest(t, router, http.MethodPut, "/v1/mistakes/"+mistake.ID.String(), body)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertLegacyMistakeResponseOmitsV12(t, rec.Body.Bytes())
		assertLegacyKeys(t, rec.Body.Bytes())
	})
}
