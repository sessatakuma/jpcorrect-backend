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

// validateMistakeEnums validates the spec §2.1 enum columns only when the
// request explicitly supplies them. Omitted fields keep the schema default on
// create and the locked row's value on update.
func validateMistakeEnums(mistake *domain.Mistake, provided map[string]json.RawMessage) error {
	if _, ok := provided["confidence"]; ok {
		switch mistake.Confidence {
		case domain.MistakeConfidenceLow, domain.MistakeConfidenceMedium, domain.MistakeConfidenceHigh:
		default:
			return errorWithMessage(domain.ErrInvalidRequest, "confidence must be low, medium or high")
		}
	}
	if _, ok := provided["latest_correction_source"]; ok {
		switch mistake.LatestCorrectionSource {
		case domain.MistakeCorrectionSourceInitial, domain.MistakeCorrectionSourceChatbot:
		default:
			return errorWithMessage(domain.ErrInvalidRequest, "latest_correction_source must be initial or chatbot")
		}
	}
	return nil
}

// applyMistakeDefaults fills the spec §2.1 columns a create omitted with the
// schema defaults instead of leaving the zero enum values for the DB to reject.
func applyMistakeDefaults(mistake *domain.Mistake, provided map[string]json.RawMessage) {
	if _, ok := provided["confidence"]; !ok {
		mistake.Confidence = domain.MistakeConfidenceMedium
	}
	if _, ok := provided["latest_correction_source"]; !ok {
		mistake.LatestCorrectionSource = domain.MistakeCorrectionSourceInitial
	}
}

// applyMistakeOmittedFields keeps every v1.2 column a raw update omitted from
// the locked row: a full-row Save must not blank the enums or clear the latest
// correction and interacted_at. An explicit value (including an explicit null
// for the nullable columns) is written as supplied.
func applyMistakeOmittedFields(mistake *domain.Mistake, existing *domain.Mistake, provided map[string]json.RawMessage) {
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

// @Summary Get a mistake by ID
// @Tags mistakes
// @Accept json
// @Produce json
// @Param id path string true "Mistake ID"
// @Success 200 {object} domain.Mistake
// @Failure 400 {object} api.ErrorResponse
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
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

	c.JSON(http.StatusOK, mistake)
}

// @Summary Create a mistake
// @Tags mistakes
// @Accept json
// @Produce json
// @Param mistake body domain.Mistake true "Mistake data"
// @Success 201 {object} domain.Mistake
// @Failure 400 {object} api.ErrorResponse
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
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

	if err := validateMistakeEnums(mistake, provided); err != nil {
		writeError(c, err)
		return
	}
	applyMistakeDefaults(mistake, provided)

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
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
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
	if err := validateMistakeEnums(mistake, provided); err != nil {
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

			applyMistakeOmittedFields(mistake, &existing, provided)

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

		applyMistakeOmittedFields(mistake, existing, provided)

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
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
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
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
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

	c.JSON(http.StatusOK, mistakes)
}

// @Summary Get mistakes by user ID
// @Tags mistakes
// @Accept json
// @Produce json
// @Param user_id path string true "User ID"
// @Success 200 {array} domain.Mistake
// @Failure 400 {object} api.ErrorResponse
// @Failure 401 {object} api.ErrorResponse
// @Failure 403 {object} api.ErrorResponse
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

	c.JSON(http.StatusOK, mistakes)
}
