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
	"gorm.io/datatypes"
	"gorm.io/gorm"

	"jpcorrect-backend/internal/domain"
	"jpcorrect-backend/internal/repository"
	"jpcorrect-backend/internal/testutil"
)

// newPracticeTestEnv wires the real handlers to a real PostgreSQL schema so the
// regression tests observe both HTTP responses and the persisted Event rows.
func newPracticeTestEnv(t *testing.T) (*gin.Engine, *gorm.DB, uuid.UUID) {
	t.Helper()

	db := testutil.NewPostgresDB(t)
	api := &API{eventRepo: repository.NewGormEventRepository(db)}
	router := gin.New()
	router.POST("/v1/practices", api.PracticeCreateHandler)
	router.PUT("/v1/practices/:id", api.PracticeUpdateHandler)

	return router, db, newPracticeActivity(t, db, 1)
}

func newPracticeActivity(t *testing.T, db *gorm.DB, sequence int) uuid.UUID {
	t.Helper()

	ctx := context.Background()
	guild := domain.Guild{ID: uuid.New(), Name: "practice api test guild " + uuid.NewString()}
	require.NoError(t, db.WithContext(ctx).Create(&guild).Error)
	activity := domain.Activity{
		ID:             uuid.New(),
		GuildID:        guild.ID,
		SequenceNumber: sequence,
		Mode:           domain.ActivityModeReport,
	}
	require.NoError(t, db.WithContext(ctx).Create(&activity).Error)
	return activity.ID
}

func newPracticeEvent(t *testing.T, db *gorm.DB, activityID uuid.UUID, kind domain.EventKind, title string) domain.Event {
	t.Helper()

	event := domain.Event{
		ID:               uuid.New(),
		ActivityID:       activityID,
		Kind:             kind,
		Title:            title,
		StartTime:        time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		ExpectedDuration: 30,
		Mode:             domain.EventModeReport,
	}
	require.NoError(t, db.WithContext(context.Background()).Create(&event).Error)
	return event
}

func servePracticeRequest(t *testing.T, router *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func reloadPracticeEvent(t *testing.T, db *gorm.DB, id uuid.UUID) domain.Event {
	t.Helper()

	var event domain.Event
	require.NoError(t, db.WithContext(context.Background()).First(&event, "id = ?", id).Error)
	return event
}

// TestPracticeCreateValidatesRequiredFields pins spec §2.1 / §3.4.3: a raw
// create must supply a non-zero activity_id and a practice or review kind, and
// an invalid request must fail before any write.
func TestPracticeCreateValidatesRequiredFields(t *testing.T) {
	router, db, activityID := newPracticeTestEnv(t)

	invalid := []struct {
		name string
		body string
	}{
		{name: "null body", body: "null"},
		{name: "invalid UUID wrapper", body: fmt.Sprintf(`{"activity_id":"x%sy","kind":"practice"}`, activityID)},
		{
			name: "omitted activity_id",
			body: `{"title":"missing activity","kind":"practice","start_time":"2026-01-01T00:00:00Z"}`,
		},
		{
			name: "null activity_id",
			body: `{"title":"null activity","activity_id":null,"kind":"practice","start_time":"2026-01-01T00:00:00Z"}`,
		},
		{
			name: "zero activity_id",
			body: `{"title":"zero activity","activity_id":"00000000-0000-0000-0000-000000000000","kind":"practice","start_time":"2026-01-01T00:00:00Z"}`,
		},
		{
			name: "malformed activity_id",
			body: `{"title":"malformed activity","activity_id":"not-a-uuid","kind":"practice","start_time":"2026-01-01T00:00:00Z"}`,
		},
		{
			name: "missing kind",
			body: fmt.Sprintf(`{"title":"missing kind","activity_id":"%s","start_time":"2026-01-01T00:00:00Z"}`, activityID),
		},
		{
			name: "empty kind",
			body: fmt.Sprintf(`{"title":"empty kind","activity_id":"%s","kind":"","start_time":"2026-01-01T00:00:00Z"}`, activityID),
		},
		{
			name: "unsupported kind",
			body: fmt.Sprintf(`{"title":"unsupported kind","activity_id":"%s","kind":"discussion","start_time":"2026-01-01T00:00:00Z"}`, activityID),
		},
	}

	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			rec := servePracticeRequest(t, router, http.MethodPost, "/v1/practices", tc.body)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			env := decodeEnvelope(t, rec)
			assert.Equal(t, "INVALID_REQUEST", env.Error.Code)
		})
	}

	var count int64
	require.NoError(t, db.WithContext(context.Background()).Model(&domain.Event{}).Count(&count).Error)
	assert.Zero(t, count, "invalid creates must not write an Event row")

	t.Run("valid create persists both fields", func(t *testing.T) {
		body := fmt.Sprintf(`{"title":"valid practice","activity_id":"%s","kind":"practice","start_time":"2026-01-01T00:00:00Z","expected_duration":30,"mode":"report"}`, activityID)
		rec := servePracticeRequest(t, router, http.MethodPost, "/v1/practices", body)

		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var created domain.Event
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
		assert.Equal(t, activityID, created.ActivityID)
		assert.Equal(t, domain.EventKindPractice, created.Kind)

		stored := reloadPracticeEvent(t, db, created.ID)
		assert.Equal(t, activityID, stored.ActivityID)
		assert.Equal(t, domain.EventKindPractice, stored.Kind)
	})
}

// TestPracticeUpdatePreservesRequiredFieldsWhenOmitted pins the PUT contract:
// omitting activity_id or kind keeps the stored values instead of clearing
// them or surfacing a foreign-key 409, while unrelated fields keep their
// existing full-replacement semantics.
func TestPracticeUpdatePreservesRequiredFieldsWhenOmitted(t *testing.T) {
	router, db, activityID := newPracticeTestEnv(t)
	event := newPracticeEvent(t, db, activityID, domain.EventKindPractice, "original")

	body := `{"title":"updated","start_time":"2026-02-01T00:00:00Z","expected_duration":45,"mode":"conversation"}`
	rec := servePracticeRequest(t, router, http.MethodPut, "/v1/practices/"+event.ID.String(), body)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var updated domain.Event
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &updated))
	assert.Equal(t, activityID, updated.ActivityID)
	assert.Equal(t, domain.EventKindPractice, updated.Kind)
	assert.Equal(t, "updated", updated.Title)

	stored := reloadPracticeEvent(t, db, event.ID)
	assert.Equal(t, event.ID, stored.ID)
	assert.Equal(t, activityID, stored.ActivityID, "omitted activity_id must keep the existing value")
	assert.Equal(t, domain.EventKindPractice, stored.Kind, "omitted kind must keep the existing value")
	assert.Equal(t, "updated", stored.Title)
	assert.Equal(t, 45.0, stored.ExpectedDuration)
	assert.Equal(t, domain.EventModeConversation, stored.Mode)
}

// TestPracticeUpdateRejectsExplicitInvalidRequiredFields pins the other half of
// the PUT contract: an explicit null or an invalid value is rejected with 400
// and leaves the stored row untouched.
func TestPracticeUpdateRejectsExplicitInvalidRequiredFields(t *testing.T) {
	router, db, activityID := newPracticeTestEnv(t)
	event := newPracticeEvent(t, db, activityID, domain.EventKindPractice, "original")

	invalid := []struct {
		name string
		body string
	}{
		{name: "null body", body: "null"},
		{name: "invalid UUID wrapper", body: fmt.Sprintf(`{"activity_id":"x%sy","kind":"practice"}`, activityID)},
		{
			name: "null activity_id",
			body: `{"title":"should not write","activity_id":null,"start_time":"2026-02-01T00:00:00Z"}`,
		},
		{
			name: "zero activity_id",
			body: `{"title":"should not write","activity_id":"00000000-0000-0000-0000-000000000000","start_time":"2026-02-01T00:00:00Z"}`,
		},
		{
			name: "malformed activity_id",
			body: `{"title":"should not write","activity_id":"not-a-uuid","start_time":"2026-02-01T00:00:00Z"}`,
		},
		{
			name: "null kind",
			body: `{"title":"should not write","kind":null,"start_time":"2026-02-01T00:00:00Z"}`,
		},
		{
			name: "empty kind",
			body: `{"title":"should not write","kind":"","start_time":"2026-02-01T00:00:00Z"}`,
		},
		{
			name: "unsupported kind",
			body: `{"title":"should not write","kind":"discussion","start_time":"2026-02-01T00:00:00Z"}`,
		},
	}

	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			rec := servePracticeRequest(t, router, http.MethodPut, "/v1/practices/"+event.ID.String(), tc.body)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			env := decodeEnvelope(t, rec)
			assert.Equal(t, "INVALID_REQUEST", env.Error.Code)

			stored := reloadPracticeEvent(t, db, event.ID)
			assert.Equal(t, activityID, stored.ActivityID)
			assert.Equal(t, domain.EventKindPractice, stored.Kind)
			assert.Equal(t, "original", stored.Title, "a rejected update must not write any field")
		})
	}

	t.Run("valid explicit values are accepted", func(t *testing.T) {
		otherActivityID := newPracticeActivity(t, db, 2)
		body := fmt.Sprintf(`{"title":"reassigned","activity_id":"%s","kind":"review","start_time":"2026-02-01T00:00:00Z"}`, otherActivityID)
		rec := servePracticeRequest(t, router, http.MethodPut, "/v1/practices/"+event.ID.String(), body)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		stored := reloadPracticeEvent(t, db, event.ID)
		assert.Equal(t, otherActivityID, stored.ActivityID)
		assert.Equal(t, domain.EventKindReview, stored.Kind)
	})
}

func newPracticeUser(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()

	user := domain.User{
		ID:    uuid.New(),
		Email: fmt.Sprintf("practice-recording-%s@example.com", uuid.NewString()),
		Name:  "Recording Host",
	}
	require.NoError(t, db.WithContext(context.Background()).Create(&user).Error)
	return user.ID
}

// TestPracticeRejectsRecordingAuditFieldsForReview pins spec §2.1: recording
// audit fields belong only to a practice Event, so a review create or update
// carrying any of them is rejected before any write.
func TestPracticeRejectsRecordingAuditFieldsForReview(t *testing.T) {
	router, db, activityID := newPracticeTestEnv(t)
	userID := newPracticeUser(t, db)

	fields := []struct {
		name  string
		field string
		value string
	}{
		{name: "recording_started_by", field: "recording_started_by", value: fmt.Sprintf(`"%s"`, userID)},
		{name: "recording_started_at", field: "recording_started_at", value: `"2026-02-01T00:00:00Z"`},
		{name: "recording_ended_at", field: "recording_ended_at", value: `"2026-02-01T00:05:00Z"`},
	}

	for _, tc := range fields {
		t.Run("post "+tc.name, func(t *testing.T) {
			body := fmt.Sprintf(
				`{"title":"review with audit","activity_id":"%s","kind":"review","start_time":"2026-02-01T00:00:00Z","%s":%s}`,
				activityID, tc.field, tc.value)
			rec := servePracticeRequest(t, router, http.MethodPost, "/v1/practices", body)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			env := decodeEnvelope(t, rec)
			assert.Equal(t, "INVALID_REQUEST", env.Error.Code)
		})
	}

	var count int64
	require.NoError(t, db.WithContext(context.Background()).Model(&domain.Event{}).Count(&count).Error)
	assert.Zero(t, count, "rejected review creates must not write an Event row")

	for _, tc := range fields {
		t.Run("put "+tc.name, func(t *testing.T) {
			putActivityID := newPracticeActivity(t, db, 1)
			event := newPracticeEvent(t, db, putActivityID, domain.EventKindReview, "original review")
			body := fmt.Sprintf(
				`{"title":"review with audit","kind":"review","start_time":"2026-02-01T00:00:00Z","%s":%s}`,
				tc.field, tc.value)
			rec := servePracticeRequest(t, router, http.MethodPut, "/v1/practices/"+event.ID.String(), body)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			env := decodeEnvelope(t, rec)
			assert.Equal(t, "INVALID_REQUEST", env.Error.Code)

			stored := reloadPracticeEvent(t, db, event.ID)
			assert.Equal(t, "original review", stored.Title, "a rejected update must not write any field")
			assert.Nil(t, stored.RecordingStartedBy)
			assert.Nil(t, stored.RecordingStartedAt)
			assert.Nil(t, stored.RecordingEndedAt)
		})
	}
}

// TestPracticeUpdateRejectsReviewWithResidualRecordingAudit pins the other
// half of the rule: converting a recorded practice Event to review must not
// silently keep its audit fields.
func TestPracticeUpdateRejectsReviewWithResidualRecordingAudit(t *testing.T) {
	router, db, activityID := newPracticeTestEnv(t)
	userID := newPracticeUser(t, db)

	started := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	ended := started.Add(5 * time.Minute)
	event := newPracticeEvent(t, db, activityID, domain.EventKindPractice, "recorded practice")
	event.RecordingStartedBy = &userID
	event.RecordingStartedAt = &started
	event.RecordingEndedAt = &ended
	require.NoError(t, db.WithContext(context.Background()).Save(&event).Error)

	body := `{"title":"switch to review","kind":"review","start_time":"2026-02-01T00:00:00Z"}`
	rec := servePracticeRequest(t, router, http.MethodPut, "/v1/practices/"+event.ID.String(), body)

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	env := decodeEnvelope(t, rec)
	assert.Equal(t, "INVALID_REQUEST", env.Error.Code)

	stored := reloadPracticeEvent(t, db, event.ID)
	assert.Equal(t, domain.EventKindPractice, stored.Kind)
	assert.Equal(t, "recorded practice", stored.Title, "a rejected update must not write any field")
	require.NotNil(t, stored.RecordingStartedBy)
	assert.Equal(t, userID, *stored.RecordingStartedBy)
	require.NotNil(t, stored.RecordingStartedAt)
	assert.True(t, started.Equal(*stored.RecordingStartedAt))
	require.NotNil(t, stored.RecordingEndedAt)
	assert.True(t, ended.Equal(*stored.RecordingEndedAt))
}

// TestPracticeUpdatePreservesAuditAndStepFieldsWhenOmitted pins the PUT
// contract for the v1.2 fields: a legacy body that omits them keeps the stored
// values instead of zeroing step progress or clearing recording audit data.
func TestPracticeUpdatePreservesAuditAndStepFieldsWhenOmitted(t *testing.T) {
	router, db, activityID := newPracticeTestEnv(t)
	userID := newPracticeUser(t, db)

	started := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	ended := started.Add(5 * time.Minute)
	event := newPracticeEvent(t, db, activityID, domain.EventKindPractice, "original")
	event.CurrentStep = 3
	event.StepDurations = datatypes.JSON(`[60,120]`)
	event.RecordingStartedBy = &userID
	event.RecordingStartedAt = &started
	event.RecordingEndedAt = &ended
	require.NoError(t, db.WithContext(context.Background()).Save(&event).Error)

	body := `{"title":"updated","start_time":"2026-02-01T00:00:00Z","expected_duration":45,"mode":"conversation"}`
	rec := servePracticeRequest(t, router, http.MethodPut, "/v1/practices/"+event.ID.String(), body)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	stored := reloadPracticeEvent(t, db, event.ID)
	assert.Equal(t, "updated", stored.Title)
	assert.Equal(t, 3, stored.CurrentStep, "omitted current_step must keep the existing value")
	assert.JSONEq(t, `[60,120]`, string(stored.StepDurations), "omitted step_durations must keep the existing value")
	require.NotNil(t, stored.RecordingStartedBy)
	assert.Equal(t, userID, *stored.RecordingStartedBy, "omitted recording_started_by must keep the existing value")
	require.NotNil(t, stored.RecordingStartedAt)
	assert.True(t, started.Equal(*stored.RecordingStartedAt), "omitted recording_started_at must keep the existing value")
	require.NotNil(t, stored.RecordingEndedAt)
	assert.True(t, ended.Equal(*stored.RecordingEndedAt), "omitted recording_ended_at must keep the existing value")
}

// TestPracticeUpdateDoesNotRetargetByBodyID guards that event_id in the PUT
// body never moves the request to another row; the path ID remains the target
// and the other Event is untouched.
func TestPracticeUpdateDoesNotRetargetByBodyID(t *testing.T) {
	router, db, activityID := newPracticeTestEnv(t)
	target := newPracticeEvent(t, db, activityID, domain.EventKindPractice, "target")
	otherActivityID := newPracticeActivity(t, db, 2)
	other := newPracticeEvent(t, db, otherActivityID, domain.EventKindPractice, "other")

	body := fmt.Sprintf(`{"event_id":"%s","title":"retarget attempt","start_time":"2026-02-01T00:00:00Z"}`, other.ID)
	rec := servePracticeRequest(t, router, http.MethodPut, "/v1/practices/"+target.ID.String(), body)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	storedTarget := reloadPracticeEvent(t, db, target.ID)
	assert.Equal(t, target.ID, storedTarget.ID)
	assert.Equal(t, "retarget attempt", storedTarget.Title)
	assert.Equal(t, activityID, storedTarget.ActivityID)
	assert.Equal(t, domain.EventKindPractice, storedTarget.Kind)

	storedOther := reloadPracticeEvent(t, db, other.ID)
	assert.Equal(t, "other", storedOther.Title, "the body event_id must not retarget another row")
	assert.Equal(t, otherActivityID, storedOther.ActivityID)
}
