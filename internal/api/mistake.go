package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"jpcorrect-backend/internal/domain"
	"jpcorrect-backend/internal/repository"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// LegacyMistakeResponse keeps the pre-v1.2 Mistake JSON contract. The legacy
// raw CRUD routes predate spec §2.1, so they must not expose (or accept) the
// four new columns confidence, latest_correction_text,
// latest_correction_source and interacted_at; issue #78 owns the admin gateway
// and #100 owns the §3.11.4 visibility rules. Field names match the fields
// that already existed on main before this branch.
type LegacyMistakeResponse struct {
	ID             uuid.UUID          `json:"mistake_id"`
	EventID        uuid.UUID          `json:"event_id"`
	UserID         uuid.UUID          `json:"user_id"`
	Type           domain.MistakeType `json:"type"`
	OriginText     string             `json:"origin_text"`
	FixedText      string             `json:"fixed_text"`
	StartOffsetSec float64            `json:"start_offset_sec"`
	EndOffsetSec   float64            `json:"end_offset_sec"`
	Comment        *string            `json:"comment"`
	Note           *string            `json:"note"`
	CreatedAt      time.Time          `json:"created_at"`
	UpdatedAt      time.Time          `json:"updated_at"`
}

// LegacyMistakeRequest is the Swagger schema for the request body accepted by
// the legacy write routes. Decoding still goes through domain.Mistake so the
// handlers can reject explicit writes to the v1.2 columns; this DTO only
// documents the pre-v1.2 fields that are actually accepted.
type LegacyMistakeRequest struct {
	ID             uuid.UUID          `json:"mistake_id"`
	EventID        uuid.UUID          `json:"event_id"`
	UserID         uuid.UUID          `json:"user_id"`
	Type           domain.MistakeType `json:"type"`
	OriginText     string             `json:"origin_text"`
	FixedText      string             `json:"fixed_text"`
	StartOffsetSec float64            `json:"start_offset_sec"`
	EndOffsetSec   float64            `json:"end_offset_sec"`
	Comment        *string            `json:"comment"`
	Note           *string            `json:"note"`
	CreatedAt      time.Time          `json:"created_at"`
	UpdatedAt      time.Time          `json:"updated_at"`
}

func toLegacyMistakeResponse(mistake *domain.Mistake) LegacyMistakeResponse {
	return LegacyMistakeResponse{
		ID:             mistake.ID,
		EventID:        mistake.EventID,
		UserID:         mistake.UserID,
		Type:           mistake.Type,
		OriginText:     mistake.OriginText,
		FixedText:      mistake.FixedText,
		StartOffsetSec: mistake.StartOffsetSec,
		EndOffsetSec:   mistake.EndOffsetSec,
		Comment:        mistake.Comment,
		Note:           mistake.Note,
		CreatedAt:      mistake.CreatedAt,
		UpdatedAt:      mistake.UpdatedAt,
	}
}

func toLegacyMistakeResponses(mistakes []*domain.Mistake) []LegacyMistakeResponse {
	out := make([]LegacyMistakeResponse, len(mistakes))
	for i, mistake := range mistakes {
		out[i] = toLegacyMistakeResponse(mistake)
	}
	return out
}

// legacyMistakeV12Fields are the spec §2.1 columns added in this schema layer.
var legacyMistakeV12Fields = []string{
	"confidence",
	"latest_correction_text",
	"latest_correction_source",
	"interacted_at",
}

// rejectLegacyMistakeV12Fields rejects any legacy request that explicitly
// carries one of the v1.2 columns instead of silently dropping it. Omitted
// fields keep their DB defaults on create and their stored values on update.
func rejectLegacyMistakeV12Fields(provided map[string]json.RawMessage) error {
	for _, field := range legacyMistakeV12Fields {
		if _, ok := provided[field]; ok {
			return errorWithMessage(domain.ErrInvalidRequest,
				field+" is not accepted by the legacy mistake routes")
		}
	}
	return nil
}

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

// applyMistakeOmittedFields keeps the stored v1.2 fields on a legacy update:
// the legacy routes reject explicit writes to them, so a full-row Save must
// copy the locked row's values instead of blanking them.
func applyMistakeOmittedFields(mistake *domain.Mistake, existing *domain.Mistake) {
	mistake.Confidence = existing.Confidence
	mistake.LatestCorrectionText = existing.LatestCorrectionText
	mistake.LatestCorrectionSource = existing.LatestCorrectionSource
	mistake.InteractedAt = existing.InteractedAt
}

// @Summary Get a mistake by ID
// @Tags mistakes
// @Accept json
// @Produce json
// @Param id path string true "Mistake ID"
// @Success 200 {object} api.LegacyMistakeResponse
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

	c.JSON(http.StatusOK, toLegacyMistakeResponse(mistake))
}

// @Summary Create a mistake
// @Tags mistakes
// @Accept json
// @Produce json
// @Param mistake body api.LegacyMistakeRequest true "Mistake data"
// @Success 201 {object} api.LegacyMistakeResponse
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

	if err := rejectLegacyMistakeV12Fields(provided); err != nil {
		writeError(c, err)
		return
	}

	// Legacy requests do not manage the spec §2.1 columns, so an omitted
	// field keeps the schema default.
	mistake.Confidence = domain.MistakeConfidenceMedium
	mistake.LatestCorrectionSource = domain.MistakeCorrectionSourceInitial
	mistake.LatestCorrectionText = nil
	mistake.InteractedAt = nil

	if err := a.mistakeRepo.Create(c.Request.Context(), mistake); err != nil {
		if errors.Is(err, domain.ErrDuplicateEntry) {
			writeError(c, errorWithMessage(domain.ErrDuplicateEntry, "Mistake already exists"))
			return
		}
		writeError(c, err)
		return
	}

	c.JSON(http.StatusCreated, toLegacyMistakeResponse(mistake))
}

// @Summary Update a mistake
// @Tags mistakes
// @Accept json
// @Produce json
// @Param id path string true "Mistake ID"
// @Param mistake body api.LegacyMistakeRequest true "Mistake data"
// @Success 200 {object} api.LegacyMistakeResponse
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
	if err := rejectLegacyMistakeV12Fields(provided); err != nil {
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

			applyMistakeOmittedFields(mistake, &existing)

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
		applyMistakeOmittedFields(mistake, existing)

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

	c.JSON(http.StatusOK, toLegacyMistakeResponse(updated))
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
// @Success 200 {array} api.LegacyMistakeResponse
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

	c.JSON(http.StatusOK, toLegacyMistakeResponses(mistakes))
}

// @Summary Get mistakes by user ID
// @Tags mistakes
// @Accept json
// @Produce json
// @Param user_id path string true "User ID"
// @Success 200 {array} api.LegacyMistakeResponse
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

	c.JSON(http.StatusOK, toLegacyMistakeResponses(mistakes))
}
