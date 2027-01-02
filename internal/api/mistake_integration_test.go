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
	router.Use(debugCallerMiddleware())
	router.POST("/v1/mistakes", api.MistakeCreateHandler)
	router.GET("/v1/mistakes/:id", api.MistakeGetHandler)
	router.PUT("/v1/mistakes/:id", api.MistakeUpdateHandler)
	router.GET("/v1/mistakes/event/:event_id", api.MistakeGetByEventHandler)
	router.GET("/v1/mistakes/user/:user_id", api.MistakeGetByUserHandler)
	return router, db
}

func serveMistakeRequest(t *testing.T, router *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return serveMistakeRequestAs(t, router, method, path, body, nil)
}

func serveMistakeRequestAs(t *testing.T, router *gin.Engine, method, path, body string, callerID *uuid.UUID) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if callerID != nil {
		req.Header.Set("X-Debug-User-ID", callerID.String())
	}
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

// TestMistakeUpdatePreservesNewFieldsWhenOmitted pins spec §2.1: a legacy
// client that omits the v1.2 fields can still update the old columns, while
// confidence, the latest correction and interacted_at keep their stored values.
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
	assert.Equal(t, domain.MistakeTypeVocab, updated.Type)
	assert.Equal(t, "updated origin", updated.OriginText)
	assert.Equal(t, "updated fixed", updated.FixedText)
	assert.Equal(t, domain.MistakeConfidenceHigh, updated.Confidence)
	assert.Equal(t, domain.MistakeCorrectionSourceChatbot, updated.LatestCorrectionSource)
	require.NotNil(t, updated.LatestCorrectionText)
	assert.Equal(t, "chatbot correction", *updated.LatestCorrectionText)
	require.NotNil(t, updated.InteractedAt)

	stored := reloadMistake(t, db, existing.ID)
	assert.Equal(t, domain.MistakeTypeVocab, stored.Type)
	assert.Equal(t, "updated origin", stored.OriginText)
	assert.Equal(t, "updated fixed", stored.FixedText)
	assert.Equal(t, domain.MistakeConfidenceHigh, stored.Confidence, "omitted confidence must keep the existing value")
	assert.Equal(t, domain.MistakeCorrectionSourceChatbot, stored.LatestCorrectionSource,
		"omitted latest_correction_source must keep the existing value")
	require.NotNil(t, stored.LatestCorrectionText, "omitted latest_correction_text must keep the existing value")
	assert.Equal(t, "chatbot correction", *stored.LatestCorrectionText)
	require.NotNil(t, stored.InteractedAt, "omitted interacted_at must keep the existing value")
	assert.True(t, existing.InteractedAt.Equal(*stored.InteractedAt))
}

// TestMistakeUpdateRejectsInvalidNewEnums pins that an explicit empty or unknown
// enum value is rejected with 400 INVALID_REQUEST and leaves the row untouched.
func TestMistakeUpdateRejectsInvalidNewEnums(t *testing.T) {
	router, db := newMistakeTestEnv(t)

	cases := []struct {
		name string
		body string
	}{
		{name: "empty confidence", body: `{"confidence":""}`},
		{name: "unknown confidence", body: `{"confidence":"very_high"}`},
		{name: "null confidence", body: `{"confidence":null}`},
		{name: "empty latest correction source", body: `{"latest_correction_source":""}`},
		{name: "unknown latest correction source", body: `{"latest_correction_source":"human"}`},
		{name: "null body", body: `null`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			existing := newMistakeFixture(t, db)

			rec := serveMistakeRequest(t, router, http.MethodPut, "/v1/mistakes/"+existing.ID.String(), tc.body)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			env := decodeEnvelope(t, rec)
			assert.Equal(t, "INVALID_REQUEST", env.Error.Code)

			stored := reloadMistake(t, db, existing.ID)
			assert.Equal(t, existing.OriginText, stored.OriginText, "a rejected update must not write any field")
			assert.Equal(t, existing.FixedText, stored.FixedText)
			assert.Equal(t, domain.MistakeConfidenceHigh, stored.Confidence)
			assert.Equal(t, domain.MistakeCorrectionSourceChatbot, stored.LatestCorrectionSource)
			require.NotNil(t, stored.LatestCorrectionText)
			assert.Equal(t, "chatbot correction", *stored.LatestCorrectionText)
			require.NotNil(t, stored.InteractedAt)
			assert.True(t, existing.InteractedAt.Equal(*stored.InteractedAt))
		})
	}
}

// TestMistakeUpdateAppliesExplicitNewFields pins the other side of presence
// detection: explicitly provided valid values (including null to clear the
// nullable correction) are applied instead of always kept from the old row.
func TestMistakeUpdateAppliesExplicitNewFields(t *testing.T) {
	router, db := newMistakeTestEnv(t)
	existing := newMistakeFixture(t, db)

	body := fmt.Sprintf(
		`{"event_id":"%s","user_id":"%s","type":"grammar","origin_text":"original origin","fixed_text":"original fixed","confidence":"low","latest_correction_source":"initial","latest_correction_text":null,"interacted_at":null}`,
		existing.EventID, existing.UserID)
	rec := serveMistakeRequest(t, router, http.MethodPut, "/v1/mistakes/"+existing.ID.String(), body)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	stored := reloadMistake(t, db, existing.ID)
	assert.Equal(t, domain.MistakeConfidenceLow, stored.Confidence)
	assert.Equal(t, domain.MistakeCorrectionSourceInitial, stored.LatestCorrectionSource)
	assert.Nil(t, stored.LatestCorrectionText)
	assert.Nil(t, stored.InteractedAt)
}

// TestMistakeCreateValidatesNewEnums pins spec §2.1 defaults and validation on
// create: omitted enums get medium/initial, while explicitly empty or unknown
// enum values are rejected before any write.
func TestMistakeCreateValidatesNewEnums(t *testing.T) {
	router, db := newMistakeTestEnv(t)
	eventID, userID := newMistakeParents(t, db)

	invalid := []struct {
		name string
		body string
	}{
		{
			name: "empty confidence",
			body: fmt.Sprintf(`{"event_id":"%s","user_id":"%s","origin_text":"o","fixed_text":"f","confidence":""}`, eventID, userID),
		},
		{
			name: "unknown confidence",
			body: fmt.Sprintf(`{"event_id":"%s","user_id":"%s","origin_text":"o","fixed_text":"f","confidence":"extreme"}`, eventID, userID),
		},
		{
			name: "null confidence",
			body: fmt.Sprintf(`{"event_id":"%s","user_id":"%s","origin_text":"o","fixed_text":"f","confidence":null}`, eventID, userID),
		},
		{
			name: "empty latest correction source",
			body: fmt.Sprintf(`{"event_id":"%s","user_id":"%s","origin_text":"o","fixed_text":"f","latest_correction_source":""}`, eventID, userID),
		},
		{
			name: "unknown latest correction source",
			body: fmt.Sprintf(`{"event_id":"%s","user_id":"%s","origin_text":"o","fixed_text":"f","latest_correction_source":"human"}`, eventID, userID),
		},
	}

	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			rec := serveMistakeRequest(t, router, http.MethodPost, "/v1/mistakes", tc.body)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			env := decodeEnvelope(t, rec)
			assert.Equal(t, "INVALID_REQUEST", env.Error.Code)
		})
	}

	var count int64
	require.NoError(t, db.WithContext(context.Background()).Model(&domain.Mistake{}).Count(&count).Error)
	assert.Zero(t, count, "rejected creates must not write a Mistake row")

	t.Run("omitted enums keep defaults", func(t *testing.T) {
		body := fmt.Sprintf(
			`{"event_id":"%s","user_id":"%s","origin_text":"o","fixed_text":"f"}`, eventID, userID)
		rec := serveMistakeRequest(t, router, http.MethodPost, "/v1/mistakes", body)

		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var created domain.Mistake
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
		assert.Equal(t, domain.MistakeConfidenceMedium, created.Confidence)
		assert.Equal(t, domain.MistakeCorrectionSourceInitial, created.LatestCorrectionSource)

		stored := reloadMistake(t, db, created.ID)
		assert.Equal(t, domain.MistakeConfidenceMedium, stored.Confidence)
		assert.Equal(t, domain.MistakeCorrectionSourceInitial, stored.LatestCorrectionSource)
		assert.Nil(t, stored.LatestCorrectionText)
		assert.Nil(t, stored.InteractedAt)
	})
}

// TestMistakeInterleavedUpdatesPreserveLatestCorrection is the lost-update
// regression: the first PUT blocks reading its body (before it opens the
// transaction), the second PUT commits new v1.2 correction fields, then the
// first finishes with the locked row's values merged in.
func TestMistakeInterleavedUpdatesPreserveLatestCorrection(t *testing.T) {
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

	interacted := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	secondBody := fmt.Sprintf(
		`{"event_id":"%s","user_id":"%s","type":"grammar","origin_text":"second origin","fixed_text":"second fixed","confidence":"low","latest_correction_source":"initial","latest_correction_text":"second correction","interacted_at":"%s"}`,
		existing.EventID, existing.UserID, interacted.Format(time.RFC3339))
	secondRec := serveMistakeRequest(t, router, http.MethodPut, "/v1/mistakes/"+existing.ID.String(), secondBody)
	require.Equal(t, http.StatusOK, secondRec.Code, secondRec.Body.String())

	close(blocked.release)
	var firstRec *httptest.ResponseRecorder
	select {
	case firstRec = <-firstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("first PUT did not complete after releasing its body")
	}
	require.Equal(t, http.StatusOK, firstRec.Code, firstRec.Body.String())

	stored := reloadMistake(t, db, existing.ID)
	assert.Equal(t, domain.MistakeTypeVocab, stored.Type, "the first request's own fields must be applied")
	assert.Equal(t, "first origin", stored.OriginText)
	assert.Equal(t, "first fixed", stored.FixedText)
	assert.Equal(t, domain.MistakeConfidenceLow, stored.Confidence,
		"the concurrent confidence must not be overwritten by the old snapshot")
	assert.Equal(t, domain.MistakeCorrectionSourceInitial, stored.LatestCorrectionSource)
	require.NotNil(t, stored.LatestCorrectionText)
	assert.Equal(t, "second correction", *stored.LatestCorrectionText)
	require.NotNil(t, stored.InteractedAt)
	assert.True(t, interacted.Equal(*stored.InteractedAt))
}

func setMistakeActivityStatus(t *testing.T, db *gorm.DB, eventID uuid.UUID, status domain.ActivityStatus) uuid.UUID {
	t.Helper()

	var event domain.Event
	require.NoError(t, db.WithContext(context.Background()).First(&event, "id = ?", eventID).Error)
	require.NoError(t, db.WithContext(context.Background()).Model(&domain.Activity{}).
		Where("id = ?", event.ActivityID).Update("status", status).Error)
	return event.ActivityID
}

// TestMistakeGetVisibilityAcrossUsersAndStates pins spec §3.11.4 on the legacy
// read endpoints: a non-owner never sees interacted_at, and the latest
// correction stays hidden in in_feedback until the Activity reaches the public
// in_review / done phases. Owners always see their own fields. The caller
// identity is exercised through both the legacy user id and SupabaseUserID.
func TestMistakeGetVisibilityAcrossUsersAndStates(t *testing.T) {
	statuses := []struct {
		name             string
		status           domain.ActivityStatus
		correctionPublic bool
	}{
		{name: "in_feedback", status: domain.ActivityStatusInFeedback},
		{name: "in_review", status: domain.ActivityStatusInReview, correctionPublic: true},
		{name: "done", status: domain.ActivityStatusDone, correctionPublic: true},
	}

	for _, sc := range statuses {
		t.Run(sc.name, func(t *testing.T) {
			router, db := newMistakeTestEnv(t)
			mistake := newMistakeFixture(t, db)
			setMistakeActivityStatus(t, db, mistake.EventID, sc.status)

			ownerSupabaseID := uuid.New()
			require.NoError(t, db.WithContext(context.Background()).
				Model(&domain.User{}).Where("id = ?", mistake.UserID).
				Update("supabase_user_id", ownerSupabaseID).Error)
			otherID := uuid.New()

			callers := []struct {
				name   string
				caller *uuid.UUID
				owner  bool
			}{
				{name: "owner by user id", caller: &mistake.UserID, owner: true},
				{name: "owner by supabase id", caller: &ownerSupabaseID, owner: true},
				{name: "other user", caller: &otherID},
				{name: "anonymous", caller: nil},
			}
			endpoints := []struct {
				name  string
				path  string
				array bool
			}{
				{name: "by id", path: "/v1/mistakes/" + mistake.ID.String()},
				{name: "by event", path: "/v1/mistakes/event/" + mistake.EventID.String(), array: true},
				{name: "by user", path: "/v1/mistakes/user/" + mistake.UserID.String(), array: true},
			}

			for _, caller := range callers {
				t.Run(caller.name, func(t *testing.T) {
					for _, ep := range endpoints {
						t.Run(ep.name, func(t *testing.T) {
							rec := serveMistakeRequestAs(t, router, http.MethodGet, ep.path, "", caller.caller)
							require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

							var got []domain.Mistake
							if ep.array {
								require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
								require.Len(t, got, 1)
							} else {
								var one domain.Mistake
								require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &one))
								got = []domain.Mistake{one}
							}

							gotMistake := got[0]
							if caller.owner {
								require.NotNil(t, gotMistake.InteractedAt, "owner must see interacted_at")
								assert.True(t, mistake.InteractedAt.Equal(*gotMistake.InteractedAt))
								require.NotNil(t, gotMistake.LatestCorrectionText, "owner must see latest correction")
								assert.Equal(t, "chatbot correction", *gotMistake.LatestCorrectionText)
								assert.Equal(t, domain.MistakeCorrectionSourceChatbot, gotMistake.LatestCorrectionSource)
								return
							}

							assert.Nil(t, gotMistake.InteractedAt, "interacted_at must be owner-only")
							if sc.correctionPublic {
								require.NotNil(t, gotMistake.LatestCorrectionText,
									"latest correction is public in %s", sc.name)
								assert.Equal(t, "chatbot correction", *gotMistake.LatestCorrectionText)
								assert.Equal(t, domain.MistakeCorrectionSourceChatbot, gotMistake.LatestCorrectionSource)
							} else {
								assert.Nil(t, gotMistake.LatestCorrectionText,
									"latest correction must stay private in %s", sc.name)
								assert.Equal(t, domain.MistakeCorrectionSourceInitial, gotMistake.LatestCorrectionSource)
							}
						})
					}
				})
			}
		})
	}
}

// TestMistakeGetVisibilityFailsClosedForUnknownState pins that an unknown or
// unreadable Activity state keeps the latest correction private for non-owners
// while still hiding interacted_at.
func TestMistakeGetVisibilityFailsClosedForUnknownState(t *testing.T) {
	router, db := newMistakeTestEnv(t)
	mistake := newMistakeFixture(t, db)
	setMistakeActivityStatus(t, db, mistake.EventID, domain.ActivityStatus("unknown_state"))
	otherID := uuid.New()

	rec := serveMistakeRequestAs(t, router, http.MethodGet,
		"/v1/mistakes/"+mistake.ID.String(), "", &otherID)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var got domain.Mistake
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Nil(t, got.InteractedAt)
	assert.Nil(t, got.LatestCorrectionText)
	assert.Equal(t, domain.MistakeCorrectionSourceInitial, got.LatestCorrectionSource)
}
