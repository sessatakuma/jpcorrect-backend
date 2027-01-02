package repository

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"jpcorrect-backend/internal/domain"
)

type gormActivityStatusRepository struct {
	db *gorm.DB
}

// NewGormActivityStatusRepository returns the repository that changes the
// status of an Activity. db may be the root handle or a transaction.
func NewGormActivityStatusRepository(db *gorm.DB) domain.ActivityStatusRepository {
	return &gormActivityStatusRepository{db: db}
}

// TransitionStatus is a compare-and-swap: it locks the Activity row FOR UPDATE
// before reading the database clock, so status_entered_at is never taken while
// waiting for another transaction to release the row. The single UPDATE still
// only touches a row that is in one of the from statuses and not yet in to, so
// two concurrent callers cannot both win. A missing Activity keeps the
// repository contract: false with no error.
func (r *gormActivityStatusRepository) TransitionStatus(ctx context.Context, activityID uuid.UUID, from []domain.ActivityStatus, to domain.ActivityStatus) (bool, error) {
	if len(from) == 0 {
		return false, nil
	}

	var moved bool
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var activity domain.Activity
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Select("id", "status").
			First(&activity, "id = ?", activityID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return MapGormError(err)
		}

		result := tx.Model(&domain.Activity{}).
			Where("id = ? AND status IN ? AND status <> ?", activityID, from, to).
			Updates(map[string]any{
				"status":            to,
				"status_entered_at": gorm.Expr("clock_timestamp()"),
				"updated_at":        gorm.Expr("clock_timestamp()"),
			})
		if result.Error != nil {
			return MapGormError(result.Error)
		}

		moved = result.RowsAffected == 1
		return nil
	})
	if err != nil {
		return false, err
	}
	return moved, nil
}
