package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"

	"jpcorrect-backend/internal/domain"
	"jpcorrect-backend/internal/repository"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// practiceRequest distinguishes omitted fields from explicit nulls on PUT.
// The outer fields shadow the embedded domain.Event fields of the same name;
// every other field keeps the existing full-replacement semantics.
type practiceRequest struct {
	domain.Event
	ActivityID json.RawMessage `json:"activity_id"`
	Kind       json.RawMessage `json:"kind"`
}

func validPracticeMode(mode domain.EventMode) bool {
	return mode == domain.EventModeReport || mode == domain.EventModeConversation
}

// decodePracticeInput reads and parses the HTTP body before any database work.
// It validates every field the request itself supplies; fields that can be
// inherited from the stored row (activity_id, kind, mode, recording/step
// fields on PUT) are filled in later from the locked row.
func decodePracticeInput(c *gin.Context) (*domain.Event, map[string]json.RawMessage, error) {
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		return nil, nil, errorWithMessage(domain.ErrInvalidRequest, err.Error())
	}

	var input *practiceRequest
	// Decode before validation so a JSON null never reaches Gin's struct validator.
	if err := json.Unmarshal(body, &input); err != nil {
		return nil, nil, errorWithMessage(domain.ErrInvalidRequest, err.Error())
	}
	if input == nil {
		return nil, nil, errorWithMessage(domain.ErrInvalidRequest, "practice data is required")
	}
	var provided map[string]json.RawMessage
	if err := json.Unmarshal(body, &provided); err != nil {
		return nil, nil, errorWithMessage(domain.ErrInvalidRequest, err.Error())
	}

	practice := &input.Event
	if input.ActivityID != nil {
		var raw string
		if err := json.Unmarshal(input.ActivityID, &raw); err != nil {
			return nil, nil, errorWithMessage(domain.ErrInvalidRequest, "activity_id must be a valid UUID")
		}
		id, err := uuid.Parse(raw)
		if err != nil || uuid.Validate(raw) != nil {
			return nil, nil, errorWithMessage(domain.ErrInvalidRequest, "activity_id must be a valid UUID")
		}
		if id == uuid.Nil {
			return nil, nil, errorWithMessage(domain.ErrInvalidRequest, "activity_id must not be zero")
		}
		practice.ActivityID = id
	}

	if input.Kind != nil {
		if err := json.Unmarshal(input.Kind, &practice.Kind); err != nil {
			return nil, nil, errorWithMessage(domain.ErrInvalidRequest, "kind must be practice or review")
		}
		if practice.Kind == "" {
			return nil, nil, errorWithMessage(domain.ErrInvalidRequest, "kind is required")
		}
		if practice.Kind != domain.EventKindPractice && practice.Kind != domain.EventKindReview {
			return nil, nil, errorWithMessage(domain.ErrInvalidRequest, "kind must be practice or review")
		}
	}

	if _, ok := provided["mode"]; ok && !validPracticeMode(practice.Mode) {
		return nil, nil, errorWithMessage(domain.ErrInvalidRequest, "mode must be report or conversation")
	}

	if _, ok := provided["recording_started_by"]; ok &&
		practice.RecordingStartedBy != nil && *practice.RecordingStartedBy == uuid.Nil {
		return nil, nil, errorWithMessage(domain.ErrInvalidRequest, "recording_started_by must not be zero")
	}

	if practice.Kind == domain.EventKindReview &&
		(practice.RecordingStartedBy != nil || practice.RecordingStartedAt != nil || practice.RecordingEndedAt != nil) {
		return nil, nil, errorWithMessage(domain.ErrInvalidRequest,
			"recording audit fields are only allowed for practice events")
	}

	return practice, provided, nil
}

// applyPracticeInput fills the fields the request omitted from the latest
// stored row (or leaves them for the caller on create) and checks the derived
// invariants that do not need the Activity row.
func applyPracticeInput(practice *domain.Event, provided map[string]json.RawMessage, existing *domain.Event) error {
	if _, ok := provided["activity_id"]; !ok && existing != nil {
		practice.ActivityID = existing.ActivityID
	}
	if practice.ActivityID == uuid.Nil {
		return errorWithMessage(domain.ErrInvalidRequest, "activity_id is required")
	}

	if _, ok := provided["kind"]; !ok && existing != nil {
		practice.Kind = existing.Kind
	}
	if practice.Kind == "" {
		return errorWithMessage(domain.ErrInvalidRequest, "kind is required")
	}
	if practice.Kind != domain.EventKindPractice && practice.Kind != domain.EventKindReview {
		return errorWithMessage(domain.ErrInvalidRequest, "kind must be practice or review")
	}

	if existing != nil {
		if _, ok := provided["mode"]; !ok {
			practice.Mode = existing.Mode
		}
		if _, ok := provided["current_step"]; !ok {
			practice.CurrentStep = existing.CurrentStep
		}
		if _, ok := provided["step_durations"]; !ok {
			practice.StepDurations = existing.StepDurations
		}
		if _, ok := provided["recording_started_by"]; !ok {
			practice.RecordingStartedBy = existing.RecordingStartedBy
		}
		if _, ok := provided["recording_started_at"]; !ok {
			practice.RecordingStartedAt = existing.RecordingStartedAt
		}
		if _, ok := provided["recording_ended_at"]; !ok {
			practice.RecordingEndedAt = existing.RecordingEndedAt
		}
	}

	if practice.Mode != "" && !validPracticeMode(practice.Mode) {
		return errorWithMessage(domain.ErrInvalidRequest, "mode must be report or conversation")
	}

	// Spec §2.1: recording audit fields belong only to the practice Event,
	// whether they arrived in this request or survived from the stored row
	// when a practice Event is converted to a review Event.
	if practice.Kind == domain.EventKindReview &&
		(practice.RecordingStartedBy != nil || practice.RecordingStartedAt != nil || practice.RecordingEndedAt != nil) {
		return errorWithMessage(domain.ErrInvalidRequest,
			"recording audit fields are only allowed for practice events")
	}
	return nil
}

// lockPracticeActivityForShare locks one Activity FOR SHARE and loads its
// authoritative mode. A missing Activity keeps the previous FK violation
// behaviour: callers render ErrHasRelatedRecords as 409 RELATED_RECORDS_EXIST.
func lockPracticeActivityForShare(tx *gorm.DB, activityID uuid.UUID) (domain.ActivityMode, error) {
	var activity domain.Activity
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).
		Select("id", "mode").
		First(&activity, "id = ?", activityID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", domain.ErrHasRelatedRecords
		}
		return "", repository.MapGormError(err)
	}
	return activity.Mode, nil
}

// lockPracticeActivitiesForShare locks every distinct Activity FOR SHARE in
// UUID order, so two transactions that touch the same pair of Activities agree
// on the lock order and cannot deadlock with each other.
func lockPracticeActivitiesForShare(tx *gorm.DB, activityIDs ...uuid.UUID) (map[uuid.UUID]domain.ActivityMode, error) {
	seen := make(map[uuid.UUID]bool, len(activityIDs))
	unique := make([]uuid.UUID, 0, len(activityIDs))
	for _, id := range activityIDs {
		if id == uuid.Nil || seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id)
	}
	sort.Slice(unique, func(i, j int) bool {
		return bytes.Compare(unique[i][:], unique[j][:]) < 0
	})

	modes := make(map[uuid.UUID]domain.ActivityMode, len(unique))
	for _, id := range unique {
		mode, err := lockPracticeActivityForShare(tx, id)
		if err != nil {
			return nil, err
		}
		modes[id] = mode
	}
	return modes, nil
}

// peekPracticeEventActivityID reads the Event's Activity without locking it, so
// the caller can lock that Activity FOR SHARE before locking the Event FOR
// UPDATE. The Event lock later confirms whether the Activity changed meanwhile.
func peekPracticeEventActivityID(tx *gorm.DB, eventID uuid.UUID) (uuid.UUID, error) {
	var event domain.Event
	if err := tx.Select("activity_id").First(&event, "id = ?", eventID).Error; err != nil {
		return uuid.Nil, repository.MapGormError(err)
	}
	return event.ActivityID, nil
}

var errPracticeEventRebound = errors.New("practice event rebound to another activity")

// applyPracticeMode enforces spec §2.1 / §2.2: Activity.mode is the source of
// truth, so an omitted mode mirrors it on both POST and PUT and any explicit
// mode that differs from it is rejected.
func applyPracticeMode(practice *domain.Event, provided map[string]json.RawMessage, activityMode domain.ActivityMode) error {
	if _, explicit := provided["mode"]; !explicit {
		practice.Mode = domain.EventMode(activityMode)
	}
	if !validPracticeMode(practice.Mode) {
		return errorWithMessage(domain.ErrInvalidRequest, "mode must be report or conversation")
	}
	if practice.Mode != domain.EventMode(activityMode) {
		return errorWithMessage(domain.ErrInvalidRequest, "mode must match activity mode")
	}
	return nil
}

// @Summary Get a practice by ID
// @Tags practices
// @Accept json
// @Produce json
// @Param id path string true "Practice ID"
// @Success 200 {object} domain.Event
// @Failure 400 {object} api.ErrorResponse
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
// @Failure 404 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Security BearerAuth
// @Router /v1/practices/{id} [get]
func (a *API) PracticeGetHandler(c *gin.Context) {
	idStr := c.Param("id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		writeError(c, errorWithMessage(domain.ErrInvalidRequest, "invalid UUID format"))
		return
	}

	practice, err := a.eventRepo.GetByID(c.Request.Context(), id)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			writeError(c, errorWithMessage(domain.ErrNotFound, "Practice not found"))
			return
		}
		writeError(c, err)
		return
	}

	c.JSON(http.StatusOK, practice)
}

// @Summary Create a practice
// @Description Raw admin management of the deprecated /v1/practices routes (§3.4.3). event.activity_id and event.kind are NOT NULL, so a body that omits either one is rejected with 400 INVALID_REQUEST (Appendix E row 40).
// @Tags practices
// @Accept json
// @Produce json
// @Param practice body domain.Event true "Practice data"
// @Success 201 {object} domain.Event
// @Failure 400 {object} api.ErrorResponse
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
// @Failure 409 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Security BearerAuth
// @Router /v1/practices [post]
func (a *API) PracticeCreateHandler(c *gin.Context) {
	practice, provided, err := decodePracticeInput(c)
	if err != nil {
		writeError(c, err)
		return
	}

	if err := applyPracticeInput(practice, provided, nil); err != nil {
		writeError(c, err)
		return
	}

	if a.db != nil {
		err := a.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
			activityMode, err := lockPracticeActivityForShare(tx, practice.ActivityID)
			if err != nil {
				return err
			}
			if err := applyPracticeMode(practice, provided, activityMode); err != nil {
				return err
			}
			if practice.ID == uuid.Nil {
				practice.ID = uuid.New()
			}
			if err := tx.Omit(clause.Associations).Create(practice).Error; err != nil {
				return repository.MapGormError(err)
			}
			return nil
		})
		if err != nil {
			if errors.Is(err, domain.ErrDuplicateEntry) {
				writeError(c, errorWithMessage(domain.ErrDuplicateEntry, "Event already exists"))
				return
			}
			writeError(c, err)
			return
		}
	} else {
		if err := a.eventRepo.Create(c.Request.Context(), practice); err != nil {
			if errors.Is(err, domain.ErrDuplicateEntry) {
				writeError(c, errorWithMessage(domain.ErrDuplicateEntry, "Event already exists"))
				return
			}
			writeError(c, err)
			return
		}
	}

	c.JSON(http.StatusCreated, practice)
}

// @Summary Update a practice
// @Tags practices
// @Accept json
// @Produce json
// @Param id path string true "Practice ID"
// @Param practice body domain.Event true "Practice data"
// @Success 200 {object} domain.Event
// @Failure 400 {object} api.ErrorResponse
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
// @Failure 404 {object} api.ErrorResponse
// @Failure 409 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Security BearerAuth
// @Router /v1/practices/{id} [put]
func (a *API) PracticeUpdateHandler(c *gin.Context) {
	idStr := c.Param("id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		writeError(c, errorWithMessage(domain.ErrInvalidRequest, "invalid UUID format"))
		return
	}

	// Decode and validate the body before opening any database transaction, so
	// a slow request cannot hold a row lock while its body is still arriving.
	practice, provided, err := decodePracticeInput(c)
	if err != nil {
		writeError(c, err)
		return
	}

	if a.db != nil {
		const maxAttempts = 8
		basePractice := *practice
		var retryActivityID uuid.UUID
		var err error
		for attempt := 0; attempt < maxAttempts; attempt++ {
			attemptPractice := basePractice
			reboundActivityID := uuid.Nil
			err = a.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
				// Lock order is Activity (FOR SHARE) then Event (FOR UPDATE),
				// the same order any transaction that syncs Activity.mode and
				// the practice Event.mode uses. Acquiring the Event first
				// would deadlock with that sync transaction.
				activityIDs := make([]uuid.UUID, 0, 2)
				if attemptPractice.ActivityID != uuid.Nil {
					activityIDs = append(activityIDs, attemptPractice.ActivityID)
				}
				peekedActivityID := retryActivityID
				if peekedActivityID == uuid.Nil {
					var err error
					peekedActivityID, err = peekPracticeEventActivityID(tx, id)
					if err != nil {
						return err
					}
				}
				activityIDs = append(activityIDs, peekedActivityID)

				activityModes, err := lockPracticeActivitiesForShare(tx, activityIDs...)
				if err != nil {
					return err
				}

				var existing domain.Event
				if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
					First(&existing, "id = ?", id).Error; err != nil {
					return repository.MapGormError(err)
				}

				// The Event may have moved to another Activity between the
				// peek and the Event lock. Never lock that Activity while
				// holding the Event lock: roll the transaction back and retry
				// from the Activity lock with the freshly observed binding.
				if _, locked := activityModes[existing.ActivityID]; !locked {
					reboundActivityID = existing.ActivityID
					return errPracticeEventRebound
				}

				if err := applyPracticeInput(&attemptPractice, provided, &existing); err != nil {
					return err
				}
				activityMode, locked := activityModes[attemptPractice.ActivityID]
				if !locked {
					reboundActivityID = existing.ActivityID
					return errPracticeEventRebound
				}
				if err := applyPracticeMode(&attemptPractice, provided, activityMode); err != nil {
					return err
				}

				attemptPractice.ID = id
				if err := tx.Omit(clause.Associations).Save(&attemptPractice).Error; err != nil {
					return repository.MapGormError(err)
				}
				return nil
			})
			if errors.Is(err, errPracticeEventRebound) {
				retryActivityID = reboundActivityID
				continue
			}
			break
		}
		if errors.Is(err, errPracticeEventRebound) {
			err = domain.ErrInternal
		}
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				writeError(c, errorWithMessage(domain.ErrNotFound, "Practice not found"))
				return
			}
			if errors.Is(err, domain.ErrDuplicateEntry) {
				writeError(c, errorWithMessage(domain.ErrDuplicateEntry, "Event already exists"))
				return
			}
			writeError(c, err)
			return
		}
	} else {
		existing, err := a.eventRepo.GetByID(c.Request.Context(), id)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				writeError(c, errorWithMessage(domain.ErrNotFound, "Practice not found"))
				return
			}
			writeError(c, err)
			return
		}

		if err := applyPracticeInput(practice, provided, existing); err != nil {
			writeError(c, err)
			return
		}

		practice.ID = id
		if err := a.eventRepo.Update(c.Request.Context(), practice); err != nil {
			if errors.Is(err, domain.ErrDuplicateEntry) {
				writeError(c, errorWithMessage(domain.ErrDuplicateEntry, "Event already exists"))
				return
			}
			writeError(c, err)
			return
		}
	}

	// Return updated object
	updated, err := a.eventRepo.GetByID(c.Request.Context(), id)
	if err != nil {
		writeError(c, err)
		return
	}

	c.JSON(http.StatusOK, updated)
}

// @Summary Delete a practice
// @Tags practices
// @Accept json
// @Produce json
// @Param id path string true "Practice ID"
// @Success 204
// @Failure 400 {object} api.ErrorResponse
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
// @Failure 404 {object} api.ErrorResponse
// @Failure 409 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Security BearerAuth
// @Router /v1/practices/{id} [delete]
func (a *API) PracticeDeleteHandler(c *gin.Context) {
	idStr := c.Param("id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		writeError(c, errorWithMessage(domain.ErrInvalidRequest, "invalid UUID format"))
		return
	}

	// Check if record exists first
	_, err = a.eventRepo.GetByID(c.Request.Context(), id)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			writeError(c, errorWithMessage(domain.ErrNotFound, "Practice not found"))
			return
		}
		writeError(c, err)
		return
	}

	if err := a.eventRepo.Delete(c.Request.Context(), id); err != nil {
		if errors.Is(err, domain.ErrHasRelatedRecords) {
			writeError(c, errorWithMessage(domain.ErrHasRelatedRecords, "cannot delete event: has related records"))
			return
		}
		writeError(c, err)
		return
	}

	c.Status(http.StatusNoContent)
}

// @Summary Get practices by user ID
// @Tags practices
// @Accept json
// @Produce json
// @Param user_id path string true "User ID"
// @Success 200 {array} domain.Event
// @Failure 400 {object} api.ErrorResponse
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Security BearerAuth
// @Router /v1/practices/user/{user_id} [get]
func (a *API) PracticeGetByUserHandler(c *gin.Context) {
	userIDStr := c.Param("user_id")
	userID, err := uuid.Parse(userIDStr)
	if err != nil {
		writeError(c, errorWithMessage(domain.ErrInvalidRequest, "invalid UUID format"))
		return
	}

	practices, err := a.eventRepo.GetByUserID(c.Request.Context(), userID)
	if err != nil {
		writeError(c, err)
		return
	}

	c.JSON(http.StatusOK, practices)
}
