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

// newMistakeTestEnv wires the raw mistake handlers to a real PostgreSQL
// schema so the tests observe both HTTP responses and persisted rows.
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

func assertMistakeV12FieldsEqual(t *testing.T, want, got domain.Mistake) {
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

// TestMistakeUpdatePreservesNewFieldsWhenOmitted pins that a raw update that
// omits the v1.2 columns still updates the old columns while confidence, the
// latest correction and interacted_at keep their stored values.
func TestMistakeUpdatePreservesNewFieldsWhenOmitted(t *testing.T) {
	router, db := newMistakeTestEnv(t)
	existing := newMistakeFixture(t, db)

	body := fmt.Sprintf(
		`{"event_id":"%s","user_id":"%s","type":"vocab","origin_text":"updated origin","fixed_text":"updated fixed","start_offset_sec":1.5,"end_offset_sec":2.5,"comment":"c","note":"n"}`,
		existing.EventID, existing.UserID)
	rec := serveMistakeRequest(t, router, http.MethodPut, "/v1/mistakes/"+existing.ID.String(), body)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var updated domain.Mistake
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
	assertMistakeV12FieldsEqual(t, existing, updated)

	stored := reloadMistake(t, db, existing.ID)
	assert.Equal(t, domain.MistakeTypeVocab, stored.Type)
	assert.Equal(t, "updated origin", stored.OriginText)
	assert.Equal(t, "updated fixed", stored.FixedText)
	assertMistakeV12FieldsEqual(t, existing, stored)
}

// TestMistakeUpdateWritesExplicitV12Fields pins that the raw admin update
// writes explicit v1.2 columns and validates their enums.
func TestMistakeUpdateWritesExplicitV12Fields(t *testing.T) {
	router, db := newMistakeTestEnv(t)
	existing := newMistakeFixture(t, db)

	newInteracted := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	latest := "admin corrected"
	body := fmt.Sprintf(
		`{"event_id":"%s","user_id":"%s","type":"vocab","origin_text":"updated origin","fixed_text":"updated fixed","confidence":"low","latest_correction_text":"%s","latest_correction_source":"initial","interacted_at":"%s"}`,
		existing.EventID, existing.UserID, latest, newInteracted.Format(time.RFC3339))
	rec := serveMistakeRequest(t, router, http.MethodPut, "/v1/mistakes/"+existing.ID.String(), body)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var updated domain.Mistake
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &updated))
	want := domain.Mistake{
		Confidence:             domain.MistakeConfidenceLow,
		LatestCorrectionText:   &latest,
		LatestCorrectionSource: domain.MistakeCorrectionSourceInitial,
		InteractedAt:           &newInteracted,
	}
	assertMistakeV12FieldsEqual(t, want, updated)

	stored := reloadMistake(t, db, existing.ID)
	assert.Equal(t, "updated origin", stored.OriginText)
	assert.Equal(t, "updated fixed", stored.FixedText)
	assertMistakeV12FieldsEqual(t, want, stored)
}

// TestMistakeUpdateClearsNullableV12Fields pins that an explicit null on the
// nullable v1.2 columns clears them while omitted enum columns keep the stored
// values.
func TestMistakeUpdateClearsNullableV12Fields(t *testing.T) {
	router, db := newMistakeTestEnv(t)
	existing := newMistakeFixture(t, db)

	body := fmt.Sprintf(
		`{"event_id":"%s","user_id":"%s","origin_text":"cleared origin","fixed_text":"cleared fixed","latest_correction_text":null,"interacted_at":null}`,
		existing.EventID, existing.UserID)
	rec := serveMistakeRequest(t, router, http.MethodPut, "/v1/mistakes/"+existing.ID.String(), body)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var updated domain.Mistake
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &updated))
	assert.Nil(t, updated.LatestCorrectionText)
	assert.Nil(t, updated.InteractedAt)
	assert.Equal(t, existing.Confidence, updated.Confidence)
	assert.Equal(t, existing.LatestCorrectionSource, updated.LatestCorrectionSource)

	stored := reloadMistake(t, db, existing.ID)
	assert.Equal(t, "cleared origin", stored.OriginText)
	assert.Equal(t, "cleared fixed", stored.FixedText)
	assert.Nil(t, stored.LatestCorrectionText)
	assert.Nil(t, stored.InteractedAt)
	assert.Equal(t, existing.Confidence, stored.Confidence)
	assert.Equal(t, existing.LatestCorrectionSource, stored.LatestCorrectionSource)
}

// TestMistakeRoutesRejectInvalidV12Enums pins that both raw write routes reject
// an explicit invalid confidence or latest_correction_source (including an
// explicit null on the NOT NULL enums) without writing any field.
func TestMistakeRoutesRejectInvalidV12Enums(t *testing.T) {
	router, db := newMistakeTestEnv(t)
	existing := newMistakeFixture(t, db)

	cases := []struct {
		name  string
		field string
		value string
	}{
		{name: "confidence invalid", field: "confidence", value: `"extreme"`},
		{name: "confidence null", field: "confidence", value: `null`},
		{name: "confidence empty", field: "confidence", value: `""`},
		{name: "source invalid", field: "latest_correction_source", value: `"manual"`},
		{name: "source null", field: "latest_correction_source", value: `null`},
	}

	for _, tc := range cases {
		t.Run("PUT "+tc.name, func(t *testing.T) {
			body := fmt.Sprintf(
				`{"event_id":"%s","user_id":"%s","origin_text":"changed origin","fixed_text":"changed fixed","%s":%s}`,
				existing.EventID, existing.UserID, tc.field, tc.value)

			rec := serveMistakeRequest(t, router, http.MethodPut, "/v1/mistakes/"+existing.ID.String(), body)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			env := decodeEnvelope(t, rec)
			assert.Equal(t, "INVALID_REQUEST", env.Error.Code)

			stored := reloadMistake(t, db, existing.ID)
			assert.Equal(t, existing.OriginText, stored.OriginText, "a rejected update must not write any field")
			assert.Equal(t, existing.FixedText, stored.FixedText)
			assertMistakeV12FieldsEqual(t, existing, stored)
		})

		t.Run("POST "+tc.name, func(t *testing.T) {
			var before int64
			require.NoError(t, db.WithContext(context.Background()).Model(&domain.Mistake{}).Count(&before).Error)

			body := fmt.Sprintf(
				`{"event_id":"%s","user_id":"%s","origin_text":"new origin","fixed_text":"new fixed","%s":%s}`,
				existing.EventID, existing.UserID, tc.field, tc.value)

			rec := serveMistakeRequest(t, router, http.MethodPost, "/v1/mistakes", body)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			env := decodeEnvelope(t, rec)
			assert.Equal(t, "INVALID_REQUEST", env.Error.Code)

			var after int64
			require.NoError(t, db.WithContext(context.Background()).Model(&domain.Mistake{}).Count(&after).Error)
			assert.Equal(t, before, after, "a rejected create must not write a Mistake row")
		})
	}

	t.Run("null body", func(t *testing.T) {
		rec := serveMistakeRequest(t, router, http.MethodPut, "/v1/mistakes/"+existing.ID.String(), `null`)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		env := decodeEnvelope(t, rec)
		assert.Equal(t, "INVALID_REQUEST", env.Error.Code)
	})
}

// TestMistakeCreateDefaultsV12FieldsWhenOmitted pins that a raw create that
// omits the v1.2 columns uses the schema defaults and returns them.
func TestMistakeCreateDefaultsV12FieldsWhenOmitted(t *testing.T) {
	router, db := newMistakeTestEnv(t)
	eventID, userID := newMistakeParents(t, db)

	body := fmt.Sprintf(
		`{"event_id":"%s","user_id":"%s","origin_text":"o","fixed_text":"f"}`, eventID, userID)
	rec := serveMistakeRequest(t, router, http.MethodPost, "/v1/mistakes", body)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var created domain.Mistake
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	assert.Equal(t, eventID, created.EventID)
	assert.Equal(t, userID, created.UserID)
	assert.Equal(t, "o", created.OriginText)
	assert.Equal(t, "f", created.FixedText)
	assert.Equal(t, domain.MistakeConfidenceMedium, created.Confidence)
	assert.Equal(t, domain.MistakeCorrectionSourceInitial, created.LatestCorrectionSource)
	assert.Nil(t, created.LatestCorrectionText)
	assert.Nil(t, created.InteractedAt)

	stored := reloadMistake(t, db, created.ID)
	assert.Equal(t, domain.MistakeConfidenceMedium, stored.Confidence)
	assert.Equal(t, domain.MistakeCorrectionSourceInitial, stored.LatestCorrectionSource)
	assert.Nil(t, stored.LatestCorrectionText)
	assert.Nil(t, stored.InteractedAt)
}

// TestMistakeCreateWritesV12Fields pins that a raw admin create writes the
// full domain.Mistake, including the four v1.2 columns, and echoes them.
func TestMistakeCreateWritesV12Fields(t *testing.T) {
	router, db := newMistakeTestEnv(t)
	eventID, userID := newMistakeParents(t, db)

	latest := "created correction"
	interactedAt := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	body := fmt.Sprintf(
		`{"event_id":"%s","user_id":"%s","type":"vocab","origin_text":"created origin","fixed_text":"created fixed","confidence":"high","latest_correction_text":"%s","latest_correction_source":"chatbot","interacted_at":"%s"}`,
		eventID, userID, latest, interactedAt.Format(time.RFC3339))
	rec := serveMistakeRequest(t, router, http.MethodPost, "/v1/mistakes", body)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var created domain.Mistake
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	want := domain.Mistake{
		Confidence:             domain.MistakeConfidenceHigh,
		LatestCorrectionText:   &latest,
		LatestCorrectionSource: domain.MistakeCorrectionSourceChatbot,
		InteractedAt:           &interactedAt,
	}
	assertMistakeV12FieldsEqual(t, want, created)

	stored := reloadMistake(t, db, created.ID)
	assert.Equal(t, "created origin", stored.OriginText)
	assert.Equal(t, "created fixed", stored.FixedText)
	assertMistakeV12FieldsEqual(t, want, stored)
}

// TestMistakeInterleavedUpdatesPreserveV12Fields is the lost-update regression
// for raw PUTs: the first PUT blocks reading its body (before it opens the
// transaction), the second PUT commits v1.2 changes, then the first finishes
// from the locked row. The omitted v1.2 columns are never cleared or
// overwritten by the first request.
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

	secondLatest := "second correction"
	secondInteracted := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	secondBody := fmt.Sprintf(
		`{"event_id":"%s","user_id":"%s","type":"grammar","origin_text":"second origin","fixed_text":"second fixed","confidence":"low","latest_correction_text":"%s","latest_correction_source":"initial","interacted_at":"%s"}`,
		existing.EventID, existing.UserID, secondLatest, secondInteracted.Format(time.RFC3339))
	secondRec := serveMistakeRequest(t, router, http.MethodPut, "/v1/mistakes/"+existing.ID.String(), secondBody)
	require.Equal(t, http.StatusOK, secondRec.Code, secondRec.Body.String())

	wantLevel := domain.Mistake{
		Confidence:             domain.MistakeConfidenceLow,
		LatestCorrectionText:   &secondLatest,
		LatestCorrectionSource: domain.MistakeCorrectionSourceInitial,
		InteractedAt:           &secondInteracted,
	}
	var secondUpdated domain.Mistake
	require.NoError(t, json.Unmarshal(secondRec.Body.Bytes(), &secondUpdated))
	assertMistakeV12FieldsEqual(t, wantLevel, secondUpdated)

	close(blocked.release)
	var firstRec *httptest.ResponseRecorder
	select {
	case firstRec = <-firstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("first PUT did not complete after releasing its body")
	}
	require.Equal(t, http.StatusOK, firstRec.Code, firstRec.Body.String())

	var firstUpdated domain.Mistake
	require.NoError(t, json.Unmarshal(firstRec.Body.Bytes(), &firstUpdated))
	assertMistakeV12FieldsEqual(t, wantLevel, firstUpdated)

	stored := reloadMistake(t, db, existing.ID)
	assert.Equal(t, domain.MistakeTypeVocab, stored.Type, "the first request's own fields must be applied")
	assert.Equal(t, "first origin", stored.OriginText)
	assert.Equal(t, "first fixed", stored.FixedText)
	assertMistakeV12FieldsEqual(t, wantLevel, stored)
}

// TestMistakeRoutesExposeV12Fields pins that all raw `/v1/mistakes` read routes
// return the complete domain.Mistake shape, including the four v1.2 columns.
func TestMistakeRoutesExposeV12Fields(t *testing.T) {
	expectedKeys := []string{
		"mistake_id", "event_id", "user_id", "type", "origin_text", "fixed_text",
		"start_offset_sec", "end_offset_sec", "comment", "note", "created_at", "updated_at",
		"confidence", "latest_correction_text", "latest_correction_source", "interacted_at",
	}

	assertDomainMistake := func(t *testing.T, body []byte, want domain.Mistake) {
		t.Helper()

		var object map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &object))
		for _, key := range expectedKeys {
			_, ok := object[key]
			assert.True(t, ok, "mistake response is missing %q: %s", key, body)
		}

		var got domain.Mistake
		require.NoError(t, json.Unmarshal(body, &got))
		assertMistakeV12FieldsEqual(t, want, got)
	}

	t.Run("get by id", func(t *testing.T) {
		router, db := newMistakeTestEnv(t)
		mistake := newMistakeFixture(t, db)

		rec := serveMistakeRequest(t, router, http.MethodGet, "/v1/mistakes/"+mistake.ID.String(), "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assertDomainMistake(t, rec.Body.Bytes(), mistake)
	})

	t.Run("get by event", func(t *testing.T) {
		router, db := newMistakeTestEnv(t)
		mistake := newMistakeFixture(t, db)

		rec := serveMistakeRequest(t, router, http.MethodGet,
			"/v1/mistakes/event/"+mistake.EventID.String(), "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var list []domain.Mistake
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
		require.Len(t, list, 1)
		assert.Equal(t, mistake.ID, list[0].ID)
		assert.Equal(t, "original origin", list[0].OriginText)
		assertMistakeV12FieldsEqual(t, mistake, list[0])
	})

	t.Run("get by user", func(t *testing.T) {
		router, db := newMistakeTestEnv(t)
		mistake := newMistakeFixture(t, db)

		rec := serveMistakeRequest(t, router, http.MethodGet,
			"/v1/mistakes/user/"+mistake.UserID.String(), "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var list []domain.Mistake
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
		require.Len(t, list, 1)
		assert.Equal(t, mistake.ID, list[0].ID)
		assertMistakeV12FieldsEqual(t, mistake, list[0])
	})
}
