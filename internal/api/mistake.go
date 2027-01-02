package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"jpcorrect-backend/internal/domain"
	"jpcorrect-backend/internal/repository"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// decodeMistakeInput decodes the legacy Mistake request body and returns the
// top-level JSON keys it carried. A JSON null body is rejected instead of
// leaving a zero Mistake to panic or overwrite the row.
func decodeMistakeInput(c *gin.Context) (*domain.Mistake, map[string]json.RawMessage, error) {
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		return nil, nil, errorWithMessage(domain.ErrInvalidRequest, err.Error())
	}

	var mistake *domain.Mistake
	if err := json.Unmarshal(body, &mistake); err != nil {
		return nil, nil, errorWithMessage(domain.ErrInvalidRequest, err.Error())
	}
	if mistake == nil {
		return nil, nil, errorWithMessage(domain.ErrInvalidRequest, "mistake data is required")
	}

	var provided map[string]json.RawMessage
	if err := json.Unmarshal(body, &provided); err != nil {
		return nil, nil, errorWithMessage(domain.ErrInvalidRequest, err.Error())
	}
	return mistake, provided, nil
}

func validMistakeConfidence(v domain.MistakeConfidence) bool {
	switch v {
	case domain.MistakeConfidenceLow, domain.MistakeConfidenceMedium, domain.MistakeConfidenceHigh:
		return true
	}
	return false
}

func validMistakeCorrectionSource(v domain.MistakeCorrectionSource) bool {
	switch v {
	case domain.MistakeCorrectionSourceInitial, domain.MistakeCorrectionSourceChatbot:
		return true
	}
	return false
}

// validateMistakeUpdateEnums checks the enum fields the request itself
// supplied, before any database transaction is opened.
func validateMistakeUpdateEnums(mistake *domain.Mistake, provided map[string]json.RawMessage) error {
	if _, ok := provided["confidence"]; ok && !validMistakeConfidence(mistake.Confidence) {
		return errorWithMessage(domain.ErrInvalidRequest,
			"confidence must be one of low, medium, high")
	}
	if _, ok := provided["latest_correction_source"]; ok && !validMistakeCorrectionSource(mistake.LatestCorrectionSource) {
		return errorWithMessage(domain.ErrInvalidRequest,
			"latest_correction_source must be one of initial, chatbot")
	}
	return nil
}

// applyMistakeOmittedFields copies the stored v1.2 fields for keys the legacy
// request omitted, so a full-row Save never blanks them.
func applyMistakeOmittedFields(mistake *domain.Mistake, provided map[string]json.RawMessage, existing *domain.Mistake) {
	if _, ok := provided["confidence"]; !ok {
		mistake.Confidence = existing.Confidence
	}
	if _, ok := provided["latest_correction_source"]; !ok {
		mistake.LatestCorrectionSource = existing.LatestCorrectionSource
	}
	if _, ok := provided["latest_correction_text"]; !ok {
		mistake.LatestCorrectionText = existing.LatestCorrectionText
	}
	if _, ok := provided["interacted_at"]; !ok {
		mistake.InteractedAt = existing.InteractedAt
	}
}

// callerIDFromContext returns the UUID stored by AuthMiddleware or the debug
// caller middleware. A missing or malformed value is treated as anonymous.
func callerIDFromContext(c *gin.Context) (uuid.UUID, bool) {
	value, ok := c.Get("userID")
	if !ok {
		return uuid.Nil, false
	}
	raw, ok := value.(string)
	if !ok {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, false
	}
	return id, true
}

// isMistakeOwner reports whether the caller is the Mistake's user, accepting
// either the legacy user id or that user's Supabase Auth id.
func (a *API) isMistakeOwner(c *gin.Context, mistake *domain.Mistake) bool {
	callerID, ok := callerIDFromContext(c)
	if !ok || mistake == nil {
		return false
	}
	if callerID == mistake.UserID {
		return true
	}
	if a.db == nil {
		return false
	}
	var owner domain.User
	if err := a.db.WithContext(c.Request.Context()).
		Select("supabase_user_id").
		First(&owner, "id = ?", mistake.UserID).Error; err != nil {
		return false
	}
	return owner.SupabaseUserID != nil && *owner.SupabaseUserID == callerID
}

// mistakeActivityStatus resolves Mistake -> Event -> Activity. A missing row or
// an unavailable database is treated as an unknown, non-public state.
func (a *API) mistakeActivityStatus(c *gin.Context, eventID uuid.UUID) (domain.ActivityStatus, bool) {
	if a.db == nil {
		return "", false
	}
	ctx := c.Request.Context()
	var event domain.Event
	if err := a.db.WithContext(ctx).Select("activity_id").
		First(&event, "id = ?", eventID).Error; err != nil {
		return "", false
	}
	var activity domain.Activity
	if err := a.db.WithContext(ctx).Select("status").
		First(&activity, "id = ?", event.ActivityID).Error; err != nil {
		return "", false
	}
	return activity.Status, true
}

// filterMistakeForCaller applies the §3.11.4 visibility rules to the legacy
// Mistake read endpoints on a copy of the row: interacted_at is always
// owner-only, and the latest correction stays private until the owning Activity
// reaches the public in_review / done ("completed") phases. Hidden fields are
// returned as null.
func (a *API) filterMistakeForCaller(c *gin.Context, mistake *domain.Mistake) *domain.Mistake {
	if mistake == nil {
		return nil
	}
	filtered := *mistake
	if a.isMistakeOwner(c, mistake) {
		return &filtered
	}
	filtered.InteractedAt = nil
	status, ok := a.mistakeActivityStatus(c, mistake.EventID)
	if !ok || (status != domain.ActivityStatusInReview && status != domain.ActivityStatusDone &&
		status != domain.ActivityStatus("completed")) {
		filtered.LatestCorrectionText = nil
		filtered.LatestCorrectionSource = domain.MistakeCorrectionSourceInitial
	}
	return &filtered
}

// @Summary Get a mistake by ID
// @Tags mistakes
// @Accept json
// @Produce json
// @Param id path string true "Mistake ID"
// @Success 200 {object} domain.Mistake
// @Failure 400 {object} api.ErrorResponse
// @Failure 404 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Security BearerAuth
// @Router /v1/mistakes/{id} [get]
func (a *API) MistakeGetHandler(c *gin.Context) {
	idStr := c.Param("id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		writeError(c, errorWithMessage(domain.ErrInvalidRequest, "invalid UUID format"))
		return
	}

	mistake, err := a.mistakeRepo.GetByID(c.Request.Context(), id)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			writeError(c, errorWithMessage(domain.ErrNotFound, "Mistake not found"))
			return
		}
		writeError(c, err)
		return
	}

	c.JSON(http.StatusOK, a.filterMistakeForCaller(c, mistake))
}

// @Summary Create a mistake
// @Tags mistakes
// @Accept json
// @Produce json
// @Param mistake body domain.Mistake true "Mistake data"
// @Success 201 {object} domain.Mistake
// @Failure 400 {object} api.ErrorResponse
// @Failure 409 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Security BearerAuth
// @Router /v1/mistakes [post]
func (a *API) MistakeCreateHandler(c *gin.Context) {
	mistake, provided, err := decodeMistakeInput(c)
	if err != nil {
		writeError(c, err)
		return
	}

	if _, ok := provided["confidence"]; ok {
		if !validMistakeConfidence(mistake.Confidence) {
			writeError(c, errorWithMessage(domain.ErrInvalidRequest,
				"confidence must be one of low, medium, high"))
			return
		}
	} else {
		mistake.Confidence = domain.MistakeConfidenceMedium
	}

	if _, ok := provided["latest_correction_source"]; ok {
		if !validMistakeCorrectionSource(mistake.LatestCorrectionSource) {
			writeError(c, errorWithMessage(domain.ErrInvalidRequest,
				"latest_correction_source must be one of initial, chatbot"))
			return
		}
	} else {
		mistake.LatestCorrectionSource = domain.MistakeCorrectionSourceInitial
	}

	if err := a.mistakeRepo.Create(c.Request.Context(), mistake); err != nil {
		if errors.Is(err, domain.ErrDuplicateEntry) {
			writeError(c, errorWithMessage(domain.ErrDuplicateEntry, "Mistake already exists"))
			return
		}
		writeError(c, err)
		return
	}

	c.JSON(http.StatusCreated, mistake)
}

// @Summary Update a mistake
// @Tags mistakes
// @Accept json
// @Produce json
// @Param id path string true "Mistake ID"
// @Param mistake body domain.Mistake true "Mistake data"
// @Success 200 {object} domain.Mistake
// @Failure 400 {object} api.ErrorResponse
// @Failure 404 {object} api.ErrorResponse
// @Failure 409 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Security BearerAuth
// @Router /v1/mistakes/{id} [put]
func (a *API) MistakeUpdateHandler(c *gin.Context) {
	idStr := c.Param("id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		writeError(c, errorWithMessage(domain.ErrInvalidRequest, "invalid UUID format"))
		return
	}

	// Decode and validate the HTTP body before opening any database
	// transaction, so a slow request cannot hold a row lock while its body is
	// still arriving.
	mistake, provided, err := decodeMistakeInput(c)
	if err != nil {
		writeError(c, err)
		return
	}
	if err := validateMistakeUpdateEnums(mistake, provided); err != nil {
		writeError(c, err)
		return
	}

	if a.db != nil {
		err := a.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
			var existing domain.Mistake
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
				First(&existing, "id = ?", id).Error; err != nil {
				return repository.MapGormError(err)
			}

			applyMistakeOmittedFields(mistake, provided, &existing)

			mistake.ID = id
			if err := tx.Omit(clause.Associations).Save(mistake).Error; err != nil {
				return repository.MapGormError(err)
			}
			return nil
		})
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				writeError(c, errorWithMessage(domain.ErrNotFound, "Mistake not found"))
				return
			}
			if errors.Is(err, domain.ErrDuplicateEntry) {
				writeError(c, errorWithMessage(domain.ErrDuplicateEntry, "Mistake already exists"))
				return
			}
			writeError(c, err)
			return
		}
	} else {
		existing, err := a.mistakeRepo.GetByID(c.Request.Context(), id)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				writeError(c, errorWithMessage(domain.ErrNotFound, "Mistake not found"))
				return
			}
			writeError(c, err)
			return
		}

		// Spec §2.1 fields omitted by legacy clients keep their stored values:
		// a full-row Save must not blank the enums or clear the latest correction.
		applyMistakeOmittedFields(mistake, provided, existing)

		mistake.ID = id
		if err := a.mistakeRepo.Update(c.Request.Context(), mistake); err != nil {
			if errors.Is(err, domain.ErrDuplicateEntry) {
				writeError(c, errorWithMessage(domain.ErrDuplicateEntry, "Mistake already exists"))
				return
			}
			writeError(c, err)
			return
		}
	}

	// Return updated object
	updated, err := a.mistakeRepo.GetByID(c.Request.Context(), id)
	if err != nil {
		writeError(c, err)
		return
	}

	c.JSON(http.StatusOK, updated)
}

// @Summary Delete a mistake
// @Tags mistakes
// @Accept json
// @Produce json
// @Param id path string true "Mistake ID"
// @Success 204
// @Failure 400 {object} api.ErrorResponse
// @Failure 404 {object} api.ErrorResponse
// @Failure 409 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Security BearerAuth
// @Router /v1/mistakes/{id} [delete]
func (a *API) MistakeDeleteHandler(c *gin.Context) {
	idStr := c.Param("id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		writeError(c, errorWithMessage(domain.ErrInvalidRequest, "invalid UUID format"))
		return
	}

	// Check if record exists first
	_, err = a.mistakeRepo.GetByID(c.Request.Context(), id)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			writeError(c, errorWithMessage(domain.ErrNotFound, "Mistake not found"))
			return
		}
		writeError(c, err)
		return
	}

	if err := a.mistakeRepo.Delete(c.Request.Context(), id); err != nil {
		if errors.Is(err, domain.ErrHasRelatedRecords) {
			writeError(c, errorWithMessage(domain.ErrHasRelatedRecords, "cannot delete mistake: has related records"))
			return
		}
		writeError(c, err)
		return
	}

	c.Status(http.StatusNoContent)
}

// @Summary Get mistakes by event ID
// @Tags mistakes
// @Accept json
// @Produce json
// @Param event_id path string true "Event ID"
// @Success 200 {array} domain.Mistake
// @Failure 400 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Security BearerAuth
// @Router /v1/mistakes/event/{event_id} [get]
func (a *API) MistakeGetByEventHandler(c *gin.Context) {
	eventIDStr := c.Param("event_id")
	eventID, err := uuid.Parse(eventIDStr)
	if err != nil {
		writeError(c, errorWithMessage(domain.ErrInvalidRequest, "invalid UUID format"))
		return
	}

	mistakes, err := a.mistakeRepo.GetByEventID(c.Request.Context(), eventID)
	if err != nil {
		writeError(c, err)
		return
	}

	filtered := make([]*domain.Mistake, len(mistakes))
	for i, mistake := range mistakes {
		filtered[i] = a.filterMistakeForCaller(c, mistake)
	}

	c.JSON(http.StatusOK, filtered)
}

// @Summary Get mistakes by user ID
// @Tags mistakes
// @Accept json
// @Produce json
// @Param user_id path string true "User ID"
// @Success 200 {array} domain.Mistake
// @Failure 400 {object} api.ErrorResponse
// @Failure 500 {object} api.ErrorResponse
// @Security BearerAuth
// @Router /v1/mistakes/user/{user_id} [get]
func (a *API) MistakeGetByUserHandler(c *gin.Context) {
	userIDStr := c.Param("user_id")
	userID, err := uuid.Parse(userIDStr)
	if err != nil {
		writeError(c, errorWithMessage(domain.ErrInvalidRequest, "invalid UUID format"))
		return
	}

	mistakes, err := a.mistakeRepo.GetByUserID(c.Request.Context(), userID)
	if err != nil {
		writeError(c, err)
		return
	}

	filtered := make([]*domain.Mistake, len(mistakes))
	for i, mistake := range mistakes {
		filtered[i] = a.filterMistakeForCaller(c, mistake)
	}

	c.JSON(http.StatusOK, filtered)
}
