package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"jpcorrect-backend/internal/domain"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// practiceRequest distinguishes omitted fields from explicit nulls on PUT.
// The outer fields shadow the embedded domain.Event fields of the same name;
// every other field keeps the existing full-replacement semantics.
type practiceRequest struct {
	domain.Event
	ActivityID json.RawMessage `json:"activity_id"`
	Kind       json.RawMessage `json:"kind"`
}

// activity_id and kind carry forward on PUT, and so do the v1.2 fields that
// only a practice Event may carry. All other fields keep their existing
// replacement semantics, and the caller sets the path ID.
func bindPractice(c *gin.Context, existing *domain.Event) (*domain.Event, error) {
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		return nil, errorWithMessage(domain.ErrInvalidRequest, err.Error())
	}

	var input *practiceRequest
	// Decode before validation so a JSON null never reaches Gin's struct validator.
	if err := json.Unmarshal(body, &input); err != nil {
		return nil, errorWithMessage(domain.ErrInvalidRequest, err.Error())
	}
	if input == nil {
		return nil, errorWithMessage(domain.ErrInvalidRequest, "practice data is required")
	}
	var provided map[string]json.RawMessage
	if err := json.Unmarshal(body, &provided); err != nil {
		return nil, errorWithMessage(domain.ErrInvalidRequest, err.Error())
	}

	practice := &input.Event
	if input.ActivityID != nil {
		var raw string
		if err := json.Unmarshal(input.ActivityID, &raw); err != nil {
			return nil, errorWithMessage(domain.ErrInvalidRequest, "activity_id must be a valid UUID")
		}
		id, err := uuid.Parse(raw)
		if err != nil || uuid.Validate(raw) != nil {
			return nil, errorWithMessage(domain.ErrInvalidRequest, "activity_id must be a valid UUID")
		}
		practice.ActivityID = id
	} else if existing != nil {
		practice.ActivityID = existing.ActivityID
	}
	if practice.ActivityID == uuid.Nil {
		return nil, errorWithMessage(domain.ErrInvalidRequest, "activity_id is required")
	}

	if input.Kind != nil {
		if err := json.Unmarshal(input.Kind, &practice.Kind); err != nil {
			return nil, errorWithMessage(domain.ErrInvalidRequest, "kind must be practice or review")
		}
	} else if existing != nil {
		practice.Kind = existing.Kind
	}
	if practice.Kind == "" {
		return nil, errorWithMessage(domain.ErrInvalidRequest, "kind is required")
	}
	if practice.Kind != domain.EventKindPractice && practice.Kind != domain.EventKindReview {
		return nil, errorWithMessage(domain.ErrInvalidRequest, "kind must be practice or review")
	}

	if existing != nil {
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

	// Spec §2.1: recording audit fields belong only to the practice Event,
	// whether they arrived in this request or survived from the stored row
	// when a practice Event is converted to a review Event.
	if practice.Kind == domain.EventKindReview &&
		(practice.RecordingStartedBy != nil || practice.RecordingStartedAt != nil || practice.RecordingEndedAt != nil) {
		return nil, errorWithMessage(domain.ErrInvalidRequest,
			"recording audit fields are only allowed for practice events")
	}
	return practice, nil
}

// @Summary Get a practice by ID
// @Tags practices
// @Accept json
// @Produce json
// @Param id path string true "Practice ID"
// @Success 200 {object} domain.Event
// @Failure 400 {object} api.ErrorResponse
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
// @Tags practices
// @Accept json
// @Produce json
// @Param practice body domain.Event true "Practice data"
// @Success 201 {object} domain.Event
// @Failure 400 {object} api.ErrorResponse
// @Failure 409 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Security BearerAuth
// @Router /v1/practices [post]
func (a *API) PracticeCreateHandler(c *gin.Context) {
	practice, err := bindPractice(c, nil)
	if err != nil {
		writeError(c, err)
		return
	}

	if err := a.eventRepo.Create(c.Request.Context(), practice); err != nil {
		if errors.Is(err, domain.ErrDuplicateEntry) {
			writeError(c, errorWithMessage(domain.ErrDuplicateEntry, "Event already exists"))
			return
		}
		writeError(c, err)
		return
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

	// Check if record exists first
	existing, err := a.eventRepo.GetByID(c.Request.Context(), id)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			writeError(c, errorWithMessage(domain.ErrNotFound, "Practice not found"))
			return
		}
		writeError(c, err)
		return
	}

	practice, err := bindPractice(c, existing)
	if err != nil {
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
