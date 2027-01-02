package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

// blockingBodyReader blocks the first body read until release is closed, which
// lets an interleaved PUT commit while the first request is still decoding its
// body (before it opens the row-locking transaction).
type blockingBodyReader struct {
	reader  io.Reader
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingBodyReader) Read(p []byte) (int, error) {
	b.once.Do(func() {
		close(b.started)
		<-b.release
	})
	return b.reader.Read(p)
}

func newBlockingJSONRequest(method, target, body string) (*http.Request, *blockingBodyReader) {
	blocked := &blockingBodyReader{
		reader:  strings.NewReader(body),
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	req := httptest.NewRequest(method, target, blocked)
	req.Header.Set("Content-Type", "application/json")
	return req, blocked
}

// newPracticeTestEnv wires the real handlers to a real PostgreSQL schema so the
// regression tests observe both HTTP responses and the persisted Event rows.
func newPracticeTestEnv(t *testing.T) (*gin.Engine, *gorm.DB, uuid.UUID) {
	t.Helper()

	db := testutil.NewPostgresDB(t)
	api := &API{db: db, eventRepo: repository.NewGormEventRepository(db)}
	router := gin.New()
	router.POST("/v1/practices", api.PracticeCreateHandler)
	router.PUT("/v1/practices/:id", api.PracticeUpdateHandler)

	return router, db, newPracticeActivity(t, db, 1)
}

func newPracticeActivity(t *testing.T, db *gorm.DB, sequence int) uuid.UUID {
	t.Helper()
	return newPracticeActivityWithMode(t, db, sequence, domain.ActivityModeReport)
}

func newPracticeActivityWithMode(t *testing.T, db *gorm.DB, sequence int, mode domain.ActivityMode) uuid.UUID {
	t.Helper()

	ctx := context.Background()
	guild := domain.Guild{ID: uuid.New(), Name: "practice api test guild " + uuid.NewString()}
	require.NoError(t, db.WithContext(ctx).Create(&guild).Error)
	activity := domain.Activity{
		ID:             uuid.New(),
		GuildID:        guild.ID,
		SequenceNumber: sequence,
		Mode:           mode,
	}
	require.NoError(t, db.WithContext(ctx).Create(&activity).Error)
	return activity.ID
}

func newPracticeEvent(t *testing.T, db *gorm.DB, activityID uuid.UUID, kind domain.EventKind, title string) domain.Event {
	t.Helper()
	return newPracticeEventWithMode(t, db, activityID, kind, domain.EventModeReport, title)
}

func newPracticeEventWithMode(t *testing.T, db *gorm.DB, activityID uuid.UUID, kind domain.EventKind, mode domain.EventMode, title string) domain.Event {
	t.Helper()

	event := domain.Event{
		ID:               uuid.New(),
		ActivityID:       activityID,
		Kind:             kind,
		Title:            title,
		StartTime:        time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		ExpectedDuration: 30,
		Mode:             mode,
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

func reloadPracticeActivity(t *testing.T, db *gorm.DB, id uuid.UUID) domain.Activity {
	t.Helper()

	var activity domain.Activity
	require.NoError(t, db.WithContext(context.Background()).First(&activity, "id = ?", id).Error)
	return activity
}

// beginActivityModeUpdate opens a transaction that changes Activity.mode but
// leaves the row locked and uncommitted until the caller commits it.
func beginActivityModeUpdate(t *testing.T, db *gorm.DB, activityID uuid.UUID, mode domain.ActivityMode) *gorm.DB {
	t.Helper()

	tx := db.WithContext(context.Background()).Begin()
	require.NoError(t, tx.Error)
	require.NoError(t, tx.Model(&domain.Activity{}).Where("id = ?", activityID).
		Update("mode", mode).Error)
	return tx
}

// waitForBlockedActivityShareLock waits until another session is blocked on a
// FOR SHARE query, proving the practice write is waiting for the Activity lock
// instead of reading an uncommitted mode.
func waitForBlockedActivityShareLock(t *testing.T, db *gorm.DB, timeout time.Duration) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for {
		var count int64
		err := db.WithContext(context.Background()).Raw(`
			SELECT count(*)
			FROM pg_stat_activity
			WHERE state = 'active'
			  AND wait_event_type = 'Lock'
			  AND pid <> pg_backend_pid()
			  AND query ILIKE '%FOR SHARE%'`).Scan(&count).Error
		require.NoError(t, err)
		if count > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("request did not wait for the Activity FOR SHARE lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func startPracticeRequest(router *gin.Engine, method, target, body string) <-chan *httptest.ResponseRecorder {
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		done <- rec
	}()
	return done
}

func awaitPracticeResponse(t *testing.T, done <-chan *httptest.ResponseRecorder, timeout time.Duration) *httptest.ResponseRecorder {
	t.Helper()

	select {
	case rec := <-done:
		return rec
	case <-time.After(timeout):
		t.Fatal("practice request did not complete")
		return nil
	}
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

	body := `{"title":"updated","start_time":"2026-02-01T00:00:00Z","expected_duration":45}`
	rec := servePracticeRequest(t, router, http.MethodPut, "/v1/practices/"+event.ID.String(), body)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var updated domain.Event
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &updated))
	assert.Equal(t, activityID, updated.ActivityID)
	assert.Equal(t, domain.EventKindPractice, updated.Kind)
	assert.Equal(t, "updated", updated.Title)
	assert.Equal(t, domain.EventModeReport, updated.Mode)

	stored := reloadPracticeEvent(t, db, event.ID)
	assert.Equal(t, event.ID, stored.ID)
	assert.Equal(t, activityID, stored.ActivityID, "omitted activity_id must keep the existing value")
	assert.Equal(t, domain.EventKindPractice, stored.Kind, "omitted kind must keep the existing value")
	assert.Equal(t, "updated", stored.Title)
	assert.Equal(t, 45.0, stored.ExpectedDuration)
	assert.Equal(t, domain.EventModeReport, stored.Mode, "omitted mode must keep the Activity's mode")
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

	body := `{"title":"updated","start_time":"2026-02-01T00:00:00Z","expected_duration":45}`
	rec := servePracticeRequest(t, router, http.MethodPut, "/v1/practices/"+event.ID.String(), body)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	stored := reloadPracticeEvent(t, db, event.ID)
	assert.Equal(t, "updated", stored.Title)
	assert.Equal(t, domain.EventModeReport, stored.Mode, "omitted mode must keep the Activity's mode")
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

// TestPracticeCreateDefaultsModeFromActivity pins spec §2.1 / §2.2: when a
// create omits mode, Event.mode mirrors the authoritative Activity.mode.
func TestPracticeCreateDefaultsModeFromActivity(t *testing.T) {
	t.Run("report activity", func(t *testing.T) {
		router, db, activityID := newPracticeTestEnv(t)
		body := fmt.Sprintf(`{"title":"report mirror","activity_id":"%s","kind":"practice","start_time":"2026-01-01T00:00:00Z"}`, activityID)
		rec := servePracticeRequest(t, router, http.MethodPost, "/v1/practices", body)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var created domain.Event
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
		assert.Equal(t, domain.EventModeReport, created.Mode)

		stored := reloadPracticeEvent(t, db, created.ID)
		assert.Equal(t, domain.EventModeReport, stored.Mode)
	})

	t.Run("conversation activity", func(t *testing.T) {
		router, db, _ := newPracticeTestEnv(t)
		activityID := newPracticeActivityWithMode(t, db, 2, domain.ActivityModeConversation)
		body := fmt.Sprintf(`{"title":"conversation mirror","activity_id":"%s","kind":"practice","start_time":"2026-01-01T00:00:00Z"}`, activityID)
		rec := servePracticeRequest(t, router, http.MethodPost, "/v1/practices", body)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var created domain.Event
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
		assert.Equal(t, domain.EventModeConversation, created.Mode)

		stored := reloadPracticeEvent(t, db, created.ID)
		assert.Equal(t, domain.EventModeConversation, stored.Mode)
	})

	t.Run("explicit matching mode", func(t *testing.T) {
		router, db, _ := newPracticeTestEnv(t)
		activityID := newPracticeActivityWithMode(t, db, 2, domain.ActivityModeConversation)
		body := fmt.Sprintf(`{"title":"explicit mirror","activity_id":"%s","kind":"practice","start_time":"2026-01-01T00:00:00Z","mode":"conversation"}`, activityID)
		rec := servePracticeRequest(t, router, http.MethodPost, "/v1/practices", body)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var created domain.Event
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
		assert.Equal(t, domain.EventModeConversation, created.Mode)
	})
}

// TestPracticeRejectsModeMismatchAndInvalidValues pins that discussion, review,
// unknown and mismatched modes are rejected with 400 INVALID_REQUEST on both
// POST and PUT, and that nothing is written.
func TestPracticeRejectsModeMismatchAndInvalidValues(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		router, db, activityID := newPracticeTestEnv(t)

		cases := []struct {
			name string
			body string
		}{
			{name: "discussion", body: fmt.Sprintf(`{"title":"bad","activity_id":"%s","kind":"practice","start_time":"2026-01-01T00:00:00Z","mode":"discussion"}`, activityID)},
			{name: "review", body: fmt.Sprintf(`{"title":"bad","activity_id":"%s","kind":"practice","start_time":"2026-01-01T00:00:00Z","mode":"review"}`, activityID)},
			{name: "unknown", body: fmt.Sprintf(`{"title":"bad","activity_id":"%s","kind":"practice","start_time":"2026-01-01T00:00:00Z","mode":"garbage"}`, activityID)},
			{name: "empty", body: fmt.Sprintf(`{"title":"bad","activity_id":"%s","kind":"practice","start_time":"2026-01-01T00:00:00Z","mode":""}`, activityID)},
			{name: "null", body: fmt.Sprintf(`{"title":"bad","activity_id":"%s","kind":"practice","start_time":"2026-01-01T00:00:00Z","mode":null}`, activityID)},
			{name: "mismatch", body: fmt.Sprintf(`{"title":"bad","activity_id":"%s","kind":"practice","start_time":"2026-01-01T00:00:00Z","mode":"conversation"}`, activityID)},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rec := servePracticeRequest(t, router, http.MethodPost, "/v1/practices", tc.body)
				require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				env := decodeEnvelope(t, rec)
				assert.Equal(t, "INVALID_REQUEST", env.Error.Code)
			})
		}

		var count int64
		require.NoError(t, db.WithContext(context.Background()).Model(&domain.Event{}).Count(&count).Error)
		assert.Zero(t, count, "rejected creates must not write an Event row")
	})

	t.Run("update", func(t *testing.T) {
		router, db, activityID := newPracticeTestEnv(t)
		event := newPracticeEvent(t, db, activityID, domain.EventKindPractice, "original")

		cases := []struct {
			name string
			body string
		}{
			{name: "discussion", body: `{"title":"bad","start_time":"2026-02-01T00:00:00Z","mode":"discussion"}`},
			{name: "review", body: `{"title":"bad","start_time":"2026-02-01T00:00:00Z","mode":"review"}`},
			{name: "unknown", body: `{"title":"bad","start_time":"2026-02-01T00:00:00Z","mode":"garbage"}`},
			{name: "empty", body: `{"title":"bad","start_time":"2026-02-01T00:00:00Z","mode":""}`},
			{name: "null", body: `{"title":"bad","start_time":"2026-02-01T00:00:00Z","mode":null}`},
			{name: "mismatch", body: `{"title":"bad","start_time":"2026-02-01T00:00:00Z","mode":"conversation"}`},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rec := servePracticeRequest(t, router, http.MethodPut, "/v1/practices/"+event.ID.String(), tc.body)
				require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				env := decodeEnvelope(t, rec)
				assert.Equal(t, "INVALID_REQUEST", env.Error.Code)

				stored := reloadPracticeEvent(t, db, event.ID)
				assert.Equal(t, "original", stored.Title, "a rejected update must not write any field")
				assert.Equal(t, domain.EventModeReport, stored.Mode)
			})
		}
	})

	t.Run("update syncs stored mode to activity when mode omitted", func(t *testing.T) {
		router, db, activityID := newPracticeTestEnv(t)
		event := newPracticeEventWithMode(t, db, activityID, domain.EventKindPractice, domain.EventModeConversation, "inconsistent")

		body := `{"title":"synced","start_time":"2026-02-01T00:00:00Z"}`
		rec := servePracticeRequest(t, router, http.MethodPut, "/v1/practices/"+event.ID.String(), body)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		stored := reloadPracticeEvent(t, db, event.ID)
		assert.Equal(t, "synced", stored.Title)
		assert.Equal(t, domain.EventModeReport, stored.Mode, "omitted mode mirrors the Activity mode")
	})
}

// TestPracticeInterleavedUpdatesPreserveConcurrentAuditAndStepFields is the
// lost-update regression: the first PUT blocks reading its body (before it
// opens the transaction), the second PUT commits recording audit data and step
// progress, then the first finishes with the locked row's values merged in.
func TestPracticeInterleavedUpdatesPreserveConcurrentAuditAndStepFields(t *testing.T) {
	router, db, activityID := newPracticeTestEnv(t)
	userID := newPracticeUser(t, db)
	event := newPracticeEvent(t, db, activityID, domain.EventKindPractice, "original")

	firstBody := `{"title":"first update","start_time":"2026-02-02T00:00:00Z","expected_duration":40}`
	req, blocked := newBlockingJSONRequest(http.MethodPut, "/v1/practices/"+event.ID.String(), firstBody)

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

	secondStarted := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	secondEnded := secondStarted.Add(2 * time.Minute)
	secondBody := fmt.Sprintf(
		`{"title":"second update","start_time":"2026-02-03T00:00:00Z","expected_duration":50,"mode":"report","recording_started_by":"%s","recording_started_at":"%s","recording_ended_at":"%s","current_step":4,"step_durations":[30,40]}`,
		userID, secondStarted.Format(time.RFC3339), secondEnded.Format(time.RFC3339))
	secondRec := servePracticeRequest(t, router, http.MethodPut, "/v1/practices/"+event.ID.String(), secondBody)
	require.Equal(t, http.StatusOK, secondRec.Code, secondRec.Body.String())

	close(blocked.release)
	var firstRec *httptest.ResponseRecorder
	select {
	case firstRec = <-firstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("first PUT did not complete after releasing its body")
	}
	require.Equal(t, http.StatusOK, firstRec.Code, firstRec.Body.String())

	stored := reloadPracticeEvent(t, db, event.ID)
	assert.Equal(t, "first update", stored.Title, "the first request's own field must be applied")
	assert.Equal(t, 40.0, stored.ExpectedDuration)
	require.NotNil(t, stored.RecordingStartedBy, "the second request's audit data must survive")
	assert.Equal(t, userID, *stored.RecordingStartedBy)
	require.NotNil(t, stored.RecordingStartedAt)
	assert.True(t, secondStarted.Equal(*stored.RecordingStartedAt))
	require.NotNil(t, stored.RecordingEndedAt)
	assert.True(t, secondEnded.Equal(*stored.RecordingEndedAt))
	assert.Equal(t, 4, stored.CurrentStep)
	assert.JSONEq(t, `[30,40]`, string(stored.StepDurations))
}

// TestPracticeUpdateRejectsInvalidBodyBeforeLookup pins that request-supplied
// invalid values are rejected in decodePracticeInput before any transaction or
// row lookup, so a nonexistent Event ID returns 400 INVALID_REQUEST instead of
// 404.
func TestPracticeUpdateRejectsInvalidBodyBeforeLookup(t *testing.T) {
	router, db, _ := newPracticeTestEnv(t)
	nonexistentID := uuid.New()

	cases := []struct {
		name string
		body string
	}{
		{
			name: "zero activity_id",
			body: `{"title":"should not write","activity_id":"00000000-0000-0000-0000-000000000000","start_time":"2026-02-01T00:00:00Z"}`,
		},
		{
			name: "zero recording_started_by",
			body: `{"title":"should not write","recording_started_by":"00000000-0000-0000-0000-000000000000","start_time":"2026-02-01T00:00:00Z"}`,
		},
		{
			name: "empty kind",
			body: `{"title":"should not write","kind":"","start_time":"2026-02-01T00:00:00Z"}`,
		},
		{
			name: "unsupported kind",
			body: `{"title":"should not write","kind":"discussion","start_time":"2026-02-01T00:00:00Z"}`,
		},
		{
			name: "invalid mode",
			body: `{"title":"should not write","mode":"discussion","start_time":"2026-02-01T00:00:00Z"}`,
		},
		{
			name: "review with recording audit",
			body: fmt.Sprintf(`{"title":"should not write","kind":"review","recording_started_by":"%s","start_time":"2026-02-01T00:00:00Z"}`, uuid.New()),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := servePracticeRequest(t, router, http.MethodPut,
				"/v1/practices/"+nonexistentID.String(), tc.body)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			env := decodeEnvelope(t, rec)
			assert.Equal(t, "INVALID_REQUEST", env.Error.Code)
		})
	}

	var count int64
	require.NoError(t, db.WithContext(context.Background()).Model(&domain.Event{}).Count(&count).Error)
	assert.Zero(t, count, "rejected updates must not write an Event row")
}

// TestPracticeWritesWaitForActivityModeChange pins spec §2.1 / §2.2: a POST or
// PUT must wait for a concurrent Activity.mode change to commit before reading
// the mode. After it commits, an explicit stale mode is rejected and an omitted
// mode mirrors the latest committed mode, leaving Event.mode consistent.
func TestPracticeWritesWaitForActivityModeChange(t *testing.T) {
	const startTime = "2026-01-01T00:00:00Z"

	t.Run("create rejects stale explicit mode", func(t *testing.T) {
		router, db, activityID := newPracticeTestEnv(t)
		tx := beginActivityModeUpdate(t, db, activityID, domain.ActivityModeConversation)
		committed := false
		defer func() {
			if !committed {
				_ = tx.Rollback()
			}
		}()

		body := fmt.Sprintf(
			`{"title":"stale create","activity_id":"%s","kind":"practice","start_time":"%s","mode":"report"}`,
			activityID, startTime)
		done := startPracticeRequest(router, http.MethodPost, "/v1/practices", body)

		waitForBlockedActivityShareLock(t, db, 5*time.Second)
		require.NoError(t, tx.Commit().Error)
		committed = true

		rec := awaitPracticeResponse(t, done, 5*time.Second)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		env := decodeEnvelope(t, rec)
		assert.Equal(t, "INVALID_REQUEST", env.Error.Code)

		var count int64
		require.NoError(t, db.WithContext(context.Background()).Model(&domain.Event{}).Count(&count).Error)
		assert.Zero(t, count, "a stale create must not write an Event row")
	})

	t.Run("create omitted mode mirrors committed activity mode", func(t *testing.T) {
		router, db, activityID := newPracticeTestEnv(t)
		tx := beginActivityModeUpdate(t, db, activityID, domain.ActivityModeConversation)
		committed := false
		defer func() {
			if !committed {
				_ = tx.Rollback()
			}
		}()

		body := fmt.Sprintf(
			`{"title":"omitted create","activity_id":"%s","kind":"practice","start_time":"%s"}`,
			activityID, startTime)
		done := startPracticeRequest(router, http.MethodPost, "/v1/practices", body)

		waitForBlockedActivityShareLock(t, db, 5*time.Second)
		require.NoError(t, tx.Commit().Error)
		committed = true

		rec := awaitPracticeResponse(t, done, 5*time.Second)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var created domain.Event
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
		assert.Equal(t, domain.EventModeConversation, created.Mode)

		stored := reloadPracticeEvent(t, db, created.ID)
		assert.Equal(t, domain.EventModeConversation, stored.Mode)
		assert.Equal(t, activityID, stored.ActivityID)
		assert.Equal(t, domain.ActivityModeConversation,
			reloadPracticeActivity(t, db, activityID).Mode)
	})

	t.Run("update rejects stale explicit mode", func(t *testing.T) {
		router, db, activityID := newPracticeTestEnv(t)
		event := newPracticeEvent(t, db, activityID, domain.EventKindPractice, "original")
		tx := beginActivityModeUpdate(t, db, activityID, domain.ActivityModeConversation)
		committed := false
		defer func() {
			if !committed {
				_ = tx.Rollback()
			}
		}()

		body := `{"title":"stale update","start_time":"2026-02-01T00:00:00Z","mode":"report"}`
		done := startPracticeRequest(router, http.MethodPut,
			"/v1/practices/"+event.ID.String(), body)

		waitForBlockedActivityShareLock(t, db, 5*time.Second)
		require.NoError(t, tx.Commit().Error)
		committed = true

		rec := awaitPracticeResponse(t, done, 5*time.Second)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		env := decodeEnvelope(t, rec)
		assert.Equal(t, "INVALID_REQUEST", env.Error.Code)

		stored := reloadPracticeEvent(t, db, event.ID)
		assert.Equal(t, "original", stored.Title, "a rejected update must not write any field")
		assert.Equal(t, domain.EventModeReport, stored.Mode)
	})

	t.Run("update omitted mode mirrors committed activity mode", func(t *testing.T) {
		router, db, activityID := newPracticeTestEnv(t)
		event := newPracticeEvent(t, db, activityID, domain.EventKindPractice, "original")
		tx := beginActivityModeUpdate(t, db, activityID, domain.ActivityModeConversation)
		committed := false
		defer func() {
			if !committed {
				_ = tx.Rollback()
			}
		}()

		body := `{"title":"omitted update","start_time":"2026-02-01T00:00:00Z"}`
		done := startPracticeRequest(router, http.MethodPut,
			"/v1/practices/"+event.ID.String(), body)

		waitForBlockedActivityShareLock(t, db, 5*time.Second)
		require.NoError(t, tx.Commit().Error)
		committed = true

		rec := awaitPracticeResponse(t, done, 5*time.Second)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var updated domain.Event
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &updated))
		assert.Equal(t, domain.EventModeConversation, updated.Mode)

		stored := reloadPracticeEvent(t, db, event.ID)
		assert.Equal(t, "omitted update", stored.Title)
		assert.Equal(t, domain.EventModeConversation, stored.Mode)
		assert.Equal(t, domain.ActivityModeConversation,
			reloadPracticeActivity(t, db, activityID).Mode)
	})
}

// TestPracticeUpdateDoesNotDeadlockWithActivityAndEventSync pins the lock
// order: a PUT locks Activity (FOR SHARE) before Event (FOR UPDATE), so it does
// not deadlock with a transaction that updates Activity.mode and then the same
// Event.mode in one transaction (spec §2.2, §3.4).
func TestPracticeUpdateDoesNotDeadlockWithActivityAndEventSync(t *testing.T) {
	router, db, activityID := newPracticeTestEnv(t)
	event := newPracticeEvent(t, db, activityID, domain.EventKindPractice, "original")

	tx := db.WithContext(context.Background()).Begin()
	require.NoError(t, tx.Error)
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback().Error
		}
	}()

	require.NoError(t, tx.Model(&domain.Activity{}).Where("id = ?", activityID).
		Update("mode", domain.ActivityModeConversation).Error)

	body := `{"title":"concurrent update","start_time":"2026-02-01T00:00:00Z"}`
	done := startPracticeRequest(router, http.MethodPut,
		"/v1/practices/"+event.ID.String(), body)

	// The PUT must be waiting for the Activity lock before it touches the Event.
	waitForBlockedActivityShareLock(t, db, 5*time.Second)

	eventDone := make(chan error, 1)
	go func() {
		eventDone <- tx.Model(&domain.Event{}).Where("id = ?", event.ID).
			Update("mode", domain.EventModeConversation).Error
	}()

	select {
	case err := <-eventDone:
		require.NoError(t, err, "updating the Event must not deadlock with the concurrent PUT")
	case <-time.After(5 * time.Second):
		t.Fatal("updating the Event did not complete while the PUT was waiting")
	}
	require.NoError(t, tx.Commit().Error)
	committed = true

	rec := awaitPracticeResponse(t, done, 5*time.Second)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	storedEvent := reloadPracticeEvent(t, db, event.ID)
	storedActivity := reloadPracticeActivity(t, db, activityID)
	assert.Equal(t, domain.ActivityModeConversation, storedActivity.Mode)
	assert.Equal(t, domain.EventMode(storedActivity.Mode), storedEvent.Mode,
		"the Event mode must match the Activity mode after both writes")
	assert.Equal(t, "concurrent update", storedEvent.Title)
}

// waitForBlockedEventLock waits until at least want sessions are active and
// blocked on the Event row lock, so the test observes the Event lock queue
// instead of relying on a fixed delay.
func waitForBlockedEventLock(t *testing.T, db *gorm.DB, want int64, timeout time.Duration) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for {
		var count int64
		err := db.WithContext(context.Background()).Raw(`
			SELECT count(*)
			FROM pg_stat_activity
			WHERE state = 'active'
			  AND wait_event_type = 'Lock'
			  AND pid <> pg_backend_pid()
			  AND query ILIKE '%"event"%'`).Scan(&count).Error
		require.NoError(t, err)
		if count >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected %d sessions waiting for the Event lock, got %d", want, count)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestPracticeUpdateRetriesWhenEventRebindsActivity pins the Activity -> Event
// lock order across a rebind: the PUT peeks Activity A, another transaction
// moves the Event to Activity B, and a sync transaction holds B while waiting
// for the Event. The PUT must roll back and retry from the Activity lock rather
// than lock B while holding the Event lock, which would deadlock.
func TestPracticeUpdateRetriesWhenEventRebindsActivity(t *testing.T) {
	router, db, activityA := newPracticeTestEnv(t)
	activityB := newPracticeActivityWithMode(t, db, 2, domain.ActivityModeConversation)
	event := newPracticeEvent(t, db, activityA, domain.EventKindPractice, "original")

	// Hold the Event row and rebind it from A to B without committing yet, so
	// the PUT's peek still observes the committed A.
	rebindTx := db.WithContext(context.Background()).Begin()
	require.NoError(t, rebindTx.Error)
	rebindCommitted := false
	defer func() {
		if !rebindCommitted {
			_ = rebindTx.Rollback().Error
		}
	}()
	require.NoError(t, rebindTx.Exec(
		"UPDATE event SET activity_id = ? WHERE id = ?", activityB, event.ID).Error)

	body := `{"title":"rebound update","start_time":"2026-02-01T00:00:00Z"}`
	done := startPracticeRequest(router, http.MethodPut,
		"/v1/practices/"+event.ID.String(), body)

	// The PUT has peeked A, locked A FOR SHARE, and is queued for Event.
	waitForBlockedEventLock(t, db, 1, 5*time.Second)

	// A sync transaction locks Activity B, then queues behind the PUT for the
	// Event lock. If the PUT later tried to lock B while holding Event, the two
	// transactions would deadlock.
	syncTx := db.WithContext(context.Background()).Begin()
	require.NoError(t, syncTx.Error)
	syncCommitted := false
	defer func() {
		if !syncCommitted {
			_ = syncTx.Rollback().Error
		}
	}()
	require.NoError(t, syncTx.Model(&domain.Activity{}).Where("id = ?", activityB).
		Update("mode", domain.ActivityModeConversation).Error)

	syncDone := make(chan error, 1)
	go func() {
		err := syncTx.Model(&domain.Event{}).Where("id = ?", event.ID).
			Update("mode", domain.EventModeConversation).Error
		if err == nil {
			err = syncTx.Commit().Error
		}
		syncDone <- err
	}()
	waitForBlockedEventLock(t, db, 2, 5*time.Second)

	require.NoError(t, rebindTx.Commit().Error)
	rebindCommitted = true

	rec := awaitPracticeResponse(t, done, 10*time.Second)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	select {
	case err := <-syncDone:
		require.NoError(t, err, "the sync transaction must not deadlock with the PUT")
	case <-time.After(5 * time.Second):
		t.Fatal("the sync transaction did not complete after releasing the Event lock")
	}
	syncCommitted = true

	storedEvent := reloadPracticeEvent(t, db, event.ID)
	storedB := reloadPracticeActivity(t, db, activityB)
	assert.Equal(t, activityB, storedEvent.ActivityID)
	assert.Equal(t, "rebound update", storedEvent.Title)
	assert.Equal(t, domain.ActivityModeConversation, storedB.Mode)
	assert.Equal(t, domain.EventMode(storedB.Mode), storedEvent.Mode,
		"the Event mode must match its rebound Activity mode")
}
