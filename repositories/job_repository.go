package repositories

import (
	"context"
	"fmt"
	"time"

	"github.com/protengplus/proteng-conductor/database"
	"github.com/protengplus/proteng-conductor/internal/logger"
	"github.com/protengplus/proteng-conductor/models"
	"github.com/protengplus/proteng-conductor/models/enum"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

//go:generate mockgen -source=job_repository.go -destination=mock_repository/mock_job_repository.go -package=mock_repository

type JobRepository interface {
	Create(job *models.Job) error
	FindById(id string) (*models.Job, error)
	FindRecent(userID string) (*models.RecentJob, error)
	Update(id string, job *models.Job) error
	Delete(id string) error
	GetAll(query map[string]interface{}) ([]*models.Job, error)
	FindStaleOngoing(updatedBefore time.Time) ([]*models.Job, error)
	AddErrorLog(id string, log string) error
	SetLatestEvaluation(id string, runId primitive.ObjectID, state models.EvaluationState) error
	FinishLatestEvaluation(id string, runId primitive.ObjectID, state models.EvaluationState) error
	ClearLatestEvaluation(id string) error
	CountByAssayType(assayTypeId string) (int64, error)
	CountByState() (map[string]int64, error)
}

type jobRepository struct {
	collection *mongo.Collection
}

func NewJobRepository() JobRepository {
	collection := database.GetCollection("jobs")
	ctx, cancel := context.WithTimeout(context.Background(), database.QueryTimeout)
	defer cancel()
	collection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.M{
			"name": "text",
		},
	})

	collection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "state", Value: 1},
			{Key: "updated_at", Value: 1},
		},
		Options: options.Index().SetName("job_state_updated_at"),
	})
	return &jobRepository{collection: collection}
}

func (jr *jobRepository) GetAll(query map[string]interface{}) ([]*models.Job, error) {
	var jobs []*models.Job
	filter := bson.M{}

	if len(query) > 0 {
		if userID, ok := query["user_id"]; ok {
			filter["user_id"] = userID
		}
		if states, ok := query["state"]; ok {
			filter["state"] = bson.M{"$in": states}
		}
		if name, ok := query["name"]; ok {
			filter["$text"] = bson.M{"$search": name}
		}
		// Filter min/max date of created_at
		createdAtFrom, _ := time.Parse(time.RFC3339, "0000-01-01T00:00:00Z")
		createdAtTo := time.Now()
		err := error(nil)
		if createdAtFromStr, ok := query["created_at_from"]; ok {
			createdAtFrom, err = time.Parse(time.RFC3339, createdAtFromStr.(string))
			if err != nil {
				return nil, err
			}
		}
		if createdAtToStr, ok := query["created_at_to"]; ok {
			createdAtTo, err = time.Parse(time.RFC3339, createdAtToStr.(string))
			if err != nil {
				return nil, err
			}
		}
		filter["created_at"] = bson.M{
			"$gte": primitive.NewDateTimeFromTime(createdAtFrom),
			"$lte": primitive.NewDateTimeFromTime(createdAtTo),
		}
	}

	options := options.Find()
	if sort, ok := query["sort"]; ok {
		if order, ok := query["order"]; ok {
			options.SetSort(bson.D{{Key: sort.(string), Value: order.(int)}})
		} else {
			options.SetSort(bson.D{{Key: sort.(string), Value: -1}})
		}
	} else {
		options.SetSort(bson.D{{Key: "created_at", Value: -1}})
	}

	ctx, cancel := context.WithTimeout(context.Background(), database.QueryTimeout)
	defer cancel()

	cursor, err := jr.collection.Find(ctx, filter, options)
	if err != nil {
		return nil, err
	}

	defer cursor.Close(ctx)

	for cursor.Next(ctx) {
		var job models.Job
		if err := cursor.Decode(&job); err != nil {
			return nil, err
		}
		jobs = append(jobs, &job)
	}

	if err := cursor.Err(); err != nil {
		return nil, err
	}

	return jobs, nil
}

func (jr *jobRepository) FindById(id string) (*models.Job, error) {
	objectId, err := primitive.ObjectIDFromHex(id)
	if err != nil {
		return nil, err
	}

	filter := bson.M{"_id": objectId}

	ctx, cancel := context.WithTimeout(context.Background(), database.QueryTimeout)
	defer cancel()

	var job models.Job
	err = jr.collection.FindOne(ctx, filter).Decode(&job)
	if err != nil {
		return nil, err
	}

	return &job, nil
}

func (jr *jobRepository) FindRecent(userID string) (*models.RecentJob, error) {
	filter := bson.M{}
	filter["user_id"] = userID

	options := options.Find()
	options.SetSort(bson.D{{Key: "created_at", Value: -1}})
	options.SetLimit(1)
	options.SetProjection(bson.M{
		"_id":         1,
		"name":        1,
		"description": 1,
	})

	ctx, cancel := context.WithTimeout(context.Background(), database.QueryTimeout)
	defer cancel()

	cursor, err := jr.collection.Find(ctx, filter, options)
	if err != nil {
		return nil, err
	}

	defer cursor.Close(ctx)

	var job models.RecentJob
	if cursor.Next(ctx) {
		if err := cursor.Decode(&job); err != nil {
			return nil, err
		}
	} else {
		return nil, nil
	}

	return &job, nil
}

func (jr *jobRepository) Create(job *models.Job) error {
	job.Id = primitive.NewObjectID()
	job.State = enum.JobStateCreated
	job.CreatedAt = time.Now()
	job.UpdatedAt = time.Now()
	job.RunTime = make(map[string]models.StageRunTime)
	job.ErrorLogs = []models.ErrLog{}
	job.EvaluationState = ""
	job.EvaluationRunId = nil

	ctx, cancel := context.WithTimeout(context.Background(), database.QueryTimeout)
	defer cancel()

	_, err := jr.collection.InsertOne(ctx, job)
	if err != nil {
		return err
	}

	return nil
}

// FindStaleOngoing returns the ongoing jobs that nothing has written
func (jr *jobRepository) FindStaleOngoing(updatedBefore time.Time) ([]*models.Job, error) {
	ctx, cancel := context.WithTimeout(context.Background(), database.QueryTimeout)
	defer cancel()

	cursor, err := jr.collection.Find(ctx, bson.M{
		"state":      string(enum.JobStateOnGoing),
		"updated_at": bson.M{"$lt": updatedBefore.UTC()},
	})
	if err != nil {
		logger.Errorf("JobRepository: FindStaleOngoing: %s", err.Error())
		return nil, err
	}
	defer cursor.Close(ctx)

	var jobs []*models.Job
	if err := cursor.All(ctx, &jobs); err != nil {
		logger.Errorf("JobRepository: FindStaleOngoing: %s", err.Error())
		return nil, err
	}
	return jobs, nil
}

func (jr *jobRepository) Update(id string, job *models.Job) error {
	objectId, err := primitive.ObjectIDFromHex(id)
	if err != nil {
		return err
	}
	filter := bson.M{"_id": objectId}

	update := bson.M{
		"$set": bson.M{
			"name":               job.Name,
			"state":              string(job.State),
			"stage_id":           job.StageId,
			"assay_type_id":      job.AssayTypeId,
			"library_result_ids": job.LibraryResultIds,
			"lab_result":         job.LabResult,
			"options":            job.Options,
			"artifact":           job.Artifacts,
			"meta":               job.Meta,
			"run_time":           job.RunTime,
			"input_protein":      job.InputProtein,
			"run_type":           job.RunType,
			"description":        job.Description,
			"is_notification_on": job.IsNotificationOn,
			"complete_at":        job.CompleteAt,
			"updated_at":         time.Now(),
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), database.QueryTimeout)
	defer cancel()

	_, err = jr.collection.UpdateOne(ctx, filter, update)
	if err != nil {
		return err
	}

	return nil
}

func (jr *jobRepository) Delete(id string) error {
	objectId, err := primitive.ObjectIDFromHex(id)
	if err != nil {
		return err
	}

	filter := bson.M{"_id": objectId}

	ctx, cancel := context.WithTimeout(context.Background(), database.QueryTimeout)
	defer cancel()

	_, err = jr.collection.DeleteOne(ctx, filter)
	if err != nil {
		return err
	}

	return nil
}

func (jr *jobRepository) AddErrorLog(id string, log string) error {
	objectId, err := primitive.ObjectIDFromHex(id)
	if err != nil {
		logger.Errorf("JobRepository: AddErrorLog: %s", err.Error())
		return err
	}

	filter := bson.M{"_id": objectId}

	update := bson.M{
		"$push": bson.M{
			"error_logs": models.ErrLog{
				Content:   log,
				Timestamp: time.Now(),
			},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), database.QueryTimeout)
	defer cancel()

	_, err = jr.collection.UpdateOne(ctx, filter, update)
	if err != nil {
		logger.Errorf("JobRepository: AddErrorLog: %s", err.Error())
		return err
	}

	return nil
}

// SetLatestEvaluation marks the job as waiting for an evaluation (PENDING, no
// run yet) or as running the given run (ONGOING).
func (jr *jobRepository) SetLatestEvaluation(id string, runId primitive.ObjectID, state models.EvaluationState) error {
	set := bson.M{"evaluation_state": state, "updated_at": time.Now()}
	update := bson.M{"$set": set}
	switch {
	case state == models.EvaluationPending && runId.IsZero():
		update["$unset"] = bson.M{"evaluation_run_id": ""}
	case state == models.EvaluationOngoing && !runId.IsZero():
		set["evaluation_run_id"] = runId
	default:
		return fmt.Errorf("latest evaluation must be PENDING without a run or ONGOING with a run")
	}
	objectId, err := primitive.ObjectIDFromHex(id)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), database.QueryTimeout)
	defer cancel()
	_, err = jr.collection.UpdateOne(ctx, bson.M{"_id": objectId}, update)
	return err
}

// FinishLatestEvaluation stores the final state of a run only while it is still
// the job's latest run, so a run that ends late never overwrites a newer one.
func (jr *jobRepository) FinishLatestEvaluation(id string, runId primitive.ObjectID, state models.EvaluationState) error {
	if state != models.EvaluationCompleted && state != models.EvaluationFailed {
		return fmt.Errorf("evaluation finish requires a terminal state")
	}
	if runId.IsZero() {
		return fmt.Errorf("evaluation finish requires a run")
	}
	objectId, err := primitive.ObjectIDFromHex(id)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), database.QueryTimeout)
	defer cancel()
	_, err = jr.collection.UpdateOne(ctx,
		bson.M{"_id": objectId, "evaluation_run_id": runId},
		bson.M{"$set": bson.M{"evaluation_state": state, "updated_at": time.Now()}},
	)
	return err
}

func (jr *jobRepository) ClearLatestEvaluation(id string) error {
	objectId, err := primitive.ObjectIDFromHex(id)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), database.QueryTimeout)
	defer cancel()
	_, err = jr.collection.UpdateOne(ctx,
		bson.M{"_id": objectId},
		bson.M{
			"$unset": bson.M{"evaluation_state": "", "evaluation_run_id": ""},
			"$set":   bson.M{"updated_at": time.Now()},
		},
	)
	return err
}

func (jr *jobRepository) CountByAssayType(assayTypeId string) (int64, error) {
	objectId, err := primitive.ObjectIDFromHex(assayTypeId)
	if err != nil {
		return 0, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), database.QueryTimeout)
	defer cancel()

	return jr.collection.CountDocuments(ctx, bson.M{"assay_type_id": objectId})
}

func (jr *jobRepository) CountByState() (map[string]int64, error) {
	return countByState(jr.collection)
}
