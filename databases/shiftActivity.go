package databases

import (
	"context"

	"github.com/linesmerrill/police-cad-api/models"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const shiftActivityName = "shift_activities"

// ShiftActivityDatabase contains the methods to use with the shift_activities collection
type ShiftActivityDatabase interface {
	Find(context.Context, interface{}, ...*options.FindOptions) ([]models.ShiftActivity, error)
	UpdateOne(context.Context, interface{}, interface{}, ...*options.UpdateOptions) error
	DeleteOne(context.Context, interface{}, ...*options.DeleteOptions) error
	CountDocuments(context.Context, interface{}, ...*options.CountOptions) (int64, error)
}

type shiftActivityDatabase struct {
	db DatabaseHelper
}

// NewShiftActivityDatabase initializes the shift_activities database accessor.
func NewShiftActivityDatabase(db DatabaseHelper) ShiftActivityDatabase {
	return &shiftActivityDatabase{db: db}
}

func (s *shiftActivityDatabase) Find(ctx context.Context, filter interface{}, opts ...*options.FindOptions) ([]models.ShiftActivity, error) {
	cur, err := s.db.Collection(shiftActivityName).Find(ctx, filter, opts...)
	if err != nil {
		return nil, err
	}
	var out []models.ShiftActivity
	if err := cur.All(ctx, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *shiftActivityDatabase) UpdateOne(ctx context.Context, filter interface{}, update interface{}, opts ...*options.UpdateOptions) error {
	_, err := s.db.Collection(shiftActivityName).UpdateOne(ctx, filter, update, opts...)
	return err
}

func (s *shiftActivityDatabase) DeleteOne(ctx context.Context, filter interface{}, opts ...*options.DeleteOptions) error {
	return s.db.Collection(shiftActivityName).DeleteOne(ctx, filter, opts...)
}

func (s *shiftActivityDatabase) CountDocuments(ctx context.Context, filter interface{}, opts ...*options.CountOptions) (int64, error) {
	return s.db.Collection(shiftActivityName).CountDocuments(ctx, filter, opts...)
}
