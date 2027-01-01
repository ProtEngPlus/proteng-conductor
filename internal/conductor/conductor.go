package conductor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/protengplus/proteng-conductor/internal/logger"
	"github.com/protengplus/proteng-conductor/internal/metrics"
	rmqPublisher "github.com/protengplus/proteng-conductor/internal/rabbitmq/publisher"
	"github.com/protengplus/proteng-conductor/models"
	"github.com/protengplus/proteng-conductor/models/enum"
	"github.com/protengplus/proteng-conductor/repositories"
)

type conductor struct {
	jobRepository              repositories.JobRepository
	mutationRepository         repositories.MutationRepository
	queryResultRepository      repositories.QueryResultRepository
	mutationResultRepository   repositories.MutationResultRepository
	publisher                  rmqPublisher.Publisher
	evaluationRunRepository    repositories.EvaluationRunRepository
	evaluationResultRepository repositories.EvaluationResultRepository
	evaluationTimeout          time.Duration
	stageTimeouts              map[string]time.Duration
}

type Conductor interface {
	Orchestrate(messagePayload string)
	OrchestrateJob(job *models.Job) error
	RunJob(job *models.Job) error
	RunMutation(mutation *models.Mutation) error
	RerunEvaluation(job *models.Job, mutation *models.Mutation, plugins []string) (*models.EvaluationRun, error)
	sendJobStatusNotificationEmail(userID string, jobID string, jobName string, jobState enum.JobState, stageID int, stageName string)
}

func NewConductor(
	jobRepository repositories.JobRepository,
	mutationRepository repositories.MutationRepository,
	queryResultRepository repositories.QueryResultRepository,
	mutationResultRepository repositories.MutationResultRepository,
	publisher rmqPublisher.Publisher,
	options ...Option,
) *conductor {
	con := &conductor{
		evaluationTimeout:        defaultEvaluationTimeout,
		stageTimeouts:            parseStageTimeouts(""),
		jobRepository:            jobRepository,
		mutationRepository:       mutationRepository,
		queryResultRepository:    queryResultRepository,
		mutationResultRepository: mutationResultRepository,
		publisher:                publisher,
	}
	for _, option := range options {
		option(con)
	}
	return con
}

func (con *conductor) Orchestrate(m string) {
	if err := con.OrchestrateWithError(m); err != nil {
		logger.Errorf("Conductor: Error processing mq payload: %v", err)
	}
}

// OrchestrateWithError lets the consumer requeue Evaluation storage failures.
func (con *conductor) OrchestrateWithError(m string) error {
	// Decode the incoming message
	var payload Payload
	if err := json.Unmarshal([]byte(m), &payload); err != nil {
		logger.Errorf("Conductor: Error unmarshal mq payload: %v", err)
		return nil
	}
	if payload.Data.StageID == EvaluationStageID {
		err := con.receiveEvaluation(payload.Data)
		if errors.Is(err, ErrInvalidEvaluation) {
			logger.Warnf("Conductor: Ignoring invalid Evaluation callback: %v", err)
			return nil
		}
		return err
	}

	// Update job data
	job := con.updateJobData(payload.Data)
	if job == nil || job.State != enum.JobStateOnGoing {
		return nil
	}

	// Orchestrate next task
	err := con.OrchestrateJob(job)
	if err != nil {
		logger.Errorf("Conductor: Error orchestrate job %s: %v", job.Id.Hex(), err)
	}
	return nil
}

// RunJob runs/retries a job
func (con *conductor) RunJob(job *models.Job) error {
	if job.State == enum.JobStateOnGoing {
		return fmt.Errorf("error: job is already ongoing")
	}
	if job.State == enum.JobStateCompleted {
		return fmt.Errorf("error: job is already completed")
	}
	if job.StageId == 2 && job.LabResult.Total == 0 {
		return fmt.Errorf("error: lab result is missing")
	}
	job.State = enum.JobStateOnGoing
	if err := con.jobRepository.Update(job.Id.Hex(), job); err != nil {
		logger.Errorf("Conductor: Runjob: Failed to update job %s: %v", job.Id.Hex(), err)
		return err
	}
	return con.OrchestrateJob(job)
}

// RunMutation runs/retries a mutation
func (con *conductor) RunMutation(mutation *models.Mutation) error {
	if mutation.State == enum.MutationStateOnGoing {
		return fmt.Errorf("error: mutation is currently running")
	}
	if mutation.State == enum.MutationStateCompleted {
		return fmt.Errorf("error: mutation is already completed")
	}
	job, err := con.jobRepository.FindById(mutation.JobId.Hex())
	if err != nil {
		logger.Errorf("Conductor: RunMutation: Failed to find job %s: %v", mutation.JobId.Hex(), err)
		return err
	}
	if job.StageId != 3 || job.State != enum.JobStateCompleted {
		return fmt.Errorf("error: job is currently running")
	}
	mutation.State = enum.MutationStateOnGoing
	if err := con.mutationRepository.Update(mutation.Id.Hex(), mutation); err != nil {
		logger.Errorf("Conductor: RunMutation: Failed to update mutation job id %s: %v", mutation.JobId.Hex(), err)
		return err
	}
	job.State = enum.JobStateOnGoing
	if err := con.jobRepository.Update(job.Id.Hex(), job); err != nil {
		logger.Errorf("Conductor: RunMutation: Failed to update job %s: %v", job.Id.Hex(), err)
		return err
	}
	if err := con.jobRepository.ClearLatestEvaluation(job.Id.Hex()); err != nil {
		logger.Errorf("Conductor: RunMutation: Failed to clear the latest evaluation of job %s: %v", job.Id.Hex(), err)
	}
	reqBodyMap := PipelineRequest{
		JobId:      mutation.JobId.Hex(),
		MutationId: mutation.Id.Hex(),
		Input:      mutation.InputProtein,
		Config:     mutation.Options,
		Artifact:   job.Artifacts,
		Meta:       job.Meta,
	}

	err = con.sendJobToPipelineComponent(job.StageId, mutation.Tool, reqBodyMap)

	if err != nil {
		logger.Errorf("Conductor: RunMutation: Failed to send job to pipeline component: %v", err)
		mutation.State = enum.MutationStateFailed
		if e := con.jobRepository.Update(job.Id.Hex(), job); e != nil {
			return e
		}
		job.State = enum.JobStateFailed
		if e := con.jobRepository.Update(job.Id.Hex(), job); e != nil {
			return e
		}
		con.jobRepository.AddErrorLog(job.Id.Hex(), err.Error())
		return err
	}
	return nil
}

const validationSetHits = 1

const minFolds = 2

func optionInt(options map[string]interface{}, tool string, key string) (int, bool) {
	toolOptions, ok := options[tool].(map[string]interface{})
	if !ok {
		return 0, false
	}
	switch value := toolOptions[key].(type) {
	case int:
		return value, true
	case int32:
		return int(value), true
	case int64:
		return int(value), true
	case float64:
		return int(value), true
	}
	return 0, false
}

func checkSelectedHits(job *models.Job, selectedHits int) error {
	if job.StageId >= len(job.Meta) {
		return nil
	}
	nSplits, ok := optionInt(job.Options, job.Meta[job.StageId], "n_splits")
	if !ok || nSplits < 2 {
		return nil
	}
	required := nSplits + validationSetHits
	if selectedHits >= required {
		return nil
	}
	return fmt.Errorf("error: the protein representation stage needs at least %d selected hits because n_splits is %d and 1 hit is kept as the validation set, but %d are selected. Select more hits, widen the query filters, or lower n_splits", required, nSplits, selectedHits)
}

func optionInts(options map[string]interface{}, tool string, key string) ([]int, bool) {
	toolOptions, ok := options[tool].(map[string]interface{})
	if !ok {
		return nil, false
	}
	values, ok := toolOptions[key].([]interface{})
	if !ok {
		return nil, false
	}
	numbers := make([]int, 0, len(values))
	for _, value := range values {
		switch number := value.(type) {
		case int:
			numbers = append(numbers, number)
		case int32:
			numbers = append(numbers, int(number))
		case int64:
			numbers = append(numbers, int(number))
		case float64:
			numbers = append(numbers, int(number))
		default:
			return nil, false
		}
	}
	return numbers, true
}

// checkLabResultFolds keeps a lab result that RidgeCV cannot cross-validate out of the top model stage
func checkLabResultFolds(job *models.Job) error {
	if job.LabResult.Total < minFolds {
		return fmt.Errorf("error: the top model stage needs at least %d lab sequences because RidgeCV cross-validates them, but %d were sent. Add more lab results before running the stage", minFolds, job.LabResult.Total)
	}
	if job.StageId >= len(job.Meta) {
		return nil
	}
	batchSizes, ok := optionInts(job.Options, job.Meta[job.StageId], "train_batch_sizes")
	if !ok || len(batchSizes) == 0 {
		return nil
	}
	smallest := batchSizes[0]
	for _, size := range batchSizes {
		if size < smallest {
			smallest = size
		}
	}
	if smallest < minFolds {
		return fmt.Errorf("error: the top model stage needs every training batch size to be at least %d because RidgeCV cross-validates each batch, but the smallest is %d. Raise the training batch sizes before running the stage", minFolds, smallest)
	}
	return nil
}

// OrchestrateJob sends a request to the next task
func (con *conductor) OrchestrateJob(job *models.Job) error {
	// Get next task
	reqBodyMap := PipelineRequest{
		JobId:    job.Id.Hex(),
		Input:    job.InputProtein,
		Config:   job.Options[job.Meta[job.StageId]],
		Artifact: job.Artifacts,
		Meta:     job.Meta,
	}
	if job.StageId == 0 {
		query_result, err := con.getCurrentQueryResult(job)
		if err != nil {
			return err
		}
		if query_result.State == enum.QueryResultStateCompleted {
			if err := con.jobRepository.Update(job.Id.Hex(), job); err != nil {
				return err
			}
			return nil
		}
		query_result.State = enum.QueryResultStateOnGoing
		if err := con.queryResultRepository.Update(query_result.Id.Hex(), query_result); err != nil {
			return err
		}
		reqBodyMap.QueryResultId = query_result.Id.Hex()
		job.RunTime["query"] = models.StageRunTime{StartTime: time.Now(), EndTime: time.Time{}}
	}
	if job.StageId == 1 {
		query_result, err := con.getCurrentQueryResult(job)
		if err != nil {
			return err
		}
		if err := checkSelectedHits(job, len(query_result.Result)); err != nil {
			job.State = enum.JobStateFailed
			if e := con.jobRepository.Update(job.Id.Hex(), job); e != nil {
				return e
			}
			con.jobRepository.AddErrorLog(job.Id.Hex(), err.Error())
			return err
		}
		reqBodyMap.QueryResult = query_result.Result
		job.RunTime["evotune"] = models.StageRunTime{StartTime: time.Now(), EndTime: time.Time{}}
	}
	if job.StageId == 2 {
		if err := checkLabResultFolds(job); err != nil {
			job.State = enum.JobStateFailed
			if e := con.jobRepository.Update(job.Id.Hex(), job); e != nil {
				return e
			}
			con.jobRepository.AddErrorLog(job.Id.Hex(), err.Error())
			return err
		}
		reqBodyMap.LabResult = job.LabResult
		job.RunTime["fittop"] = models.StageRunTime{StartTime: time.Now(), EndTime: time.Time{}}
	}
	if job.StageId == 3 {
		mutation, err := con.getCurrentMutation(job)
		if err != nil {
			return err
		}
		if mutation.State == enum.MutationStateCompleted {
			if len(job.EvaluationPlugins) > 0 {
				// a one-step job waits here after mutation; Run starts its evaluation
				return con.resumeEvaluation(job, mutation)
			}
			job.State = enum.JobStateCompleted
			if err := con.jobRepository.Update(job.Id.Hex(), job); err != nil {
				return err
			}
			return nil
		}
		mutation.State = enum.MutationStateOnGoing
		if err := con.mutationRepository.Update(mutation.Id.Hex(), mutation); err != nil {
			return err
		}
		reqBodyMap.MutationId = mutation.Id.Hex()
		reqBodyMap.Config = mutation.Options
		job.RunTime["mutation"] = models.StageRunTime{StartTime: time.Now(), EndTime: time.Time{}}
	}

	job.UpdatedAt = time.Now()
	if err := con.jobRepository.Update(job.Id.Hex(), job); err != nil {
		return err
	}

	err := con.sendJobToPipelineComponent(job.StageId, job.Meta[job.StageId], reqBodyMap)

	if err != nil {
		logger.Errorf("Conductor: OrchestrateJob: Failed to send job to pipeline component: %v", err)
		job.State = enum.JobStateFailed
		if e := con.jobRepository.Update(job.Id.Hex(), job); e != nil {
			return e
		}
		if job.StageId == 3 {
			mutation, err := con.mutationRepository.FindById(reqBodyMap.MutationId)
			if err != nil {
				return err
			}
			mutation.State = enum.MutationStateFailed
			if e := con.mutationRepository.Update(mutation.Id.Hex(), mutation); e != nil {
				return e
			}
		}
		con.jobRepository.AddErrorLog(job.Id.Hex(), err.Error())
		return err
	}
	return nil
}

type stageCheck int

const (
	stageMatch stageCheck = iota
	stageStale            // stage the job already passed
	stageAhead            // stage the job has not reached
)

func checkStage(jobStage, msgStage int) stageCheck {
	switch {
	case msgStage == jobStage:
		return stageMatch
	case msgStage < jobStage:
		return stageStale
	default:
		return stageAhead
	}
}

func (con *conductor) updateJobData(data Data) *models.Job {
	job, err := con.jobRepository.FindById(data.JobID)
	if err != nil {
		logger.Errorf("Conductor: updateJobData: Failed to find job %s : %v", data.JobID, err)
		return nil
	}

	// a result that arrives after the job stopped must not move it on
	if job.State != enum.JobStateOnGoing {
		logger.Warnf("Conductor: updateJobData: JobID %s: ignoring result for stage %d, the job is already %s", data.JobID, data.StageID, job.State)
		con.jobRepository.AddErrorLog(data.JobID, fmt.Sprintf("warn: ignored result for stage %d, the job is already %s", data.StageID, job.State))
		return nil
	}

	switch checkStage(job.StageId, data.StageID) {
	case stageStale:
		logger.Warnf("Conductor: updateJobData: JobID %s: ignoring stale message for stage %d, job is at stage %d", data.JobID, data.StageID, job.StageId)
		con.jobRepository.AddErrorLog(data.JobID, fmt.Sprintf("warn: ignored stale message for stage %d", data.StageID))
		return nil

	case stageAhead:
		logger.Errorf("Conductor: updateJobData: JobID %s: message for stage %d but job is at stage %d", data.JobID, data.StageID, job.StageId)
		job.State = enum.JobStateFailed
		if err := con.jobRepository.Update(data.JobID, job); err != nil {
			logger.Errorf("Conductor: updateJobData: Failed to update job %s: %v", data.JobID, err)
			return nil
		}
		con.jobRepository.AddErrorLog(data.JobID, fmt.Sprintf("error: message for stage %d but job is at stage %d", data.StageID, job.StageId))
		con.notifyJobStatus(job, enum.JobStateFailed)
		return nil
	}

	if data.StageID == 0 {
		con.updateQueryResultData(data)
		job.RunTime["query"] = models.StageRunTime{StartTime: job.RunTime["query"].StartTime, EndTime: time.Now()}
		metrics.ObserveStage("query", job.RunTime["query"])
	}

	if data.StageID == 1 {
		job.RunTime["evotune"] = models.StageRunTime{StartTime: job.RunTime["evotune"].StartTime, EndTime: time.Now()}
		metrics.ObserveStage("evotune", job.RunTime["evotune"])
	}

	if data.StageID == 2 {
		job.RunTime["fittop"] = models.StageRunTime{StartTime: job.RunTime["fittop"].StartTime, EndTime: time.Now()}
		metrics.ObserveStage("fittop", job.RunTime["fittop"])
	}

	if data.StageID == 3 {
		if state := con.updateMutationData(data); state != "" {
			con.notifyJobStatus(job, state)
		}
		return nil
	}

	if data.Status == string(enum.JobStateFailed) {
		job.State = enum.JobStateFailed
		logger.Infof("Conductor: updateJobData: Job %s failed %v", data.JobID, data.Error)
		con.notifyJobStatus(job, enum.JobStateFailed)
		if err := con.jobRepository.Update(data.JobID, job); err != nil {
			logger.Errorf("Conductor: updateJobData: Failed to update job %s: %v", data.JobID, err)
			return nil
		}
		con.jobRepository.AddErrorLog(data.JobID, data.Error)
		return nil
	}

	state, stage_id := getNextStage(*job, data)
	job.State = state

	if state == enum.JobStateFailed && (stage_id != 2 || (stage_id == 2 && job.LabResult.Total != 0)) {
		logger.Infof("Conductor: updateJobData: Error: Invalid stage")
		con.notifyJobStatus(job, enum.JobStateFailed)
		if err := con.jobRepository.Update(data.JobID, job); err != nil {
			logger.Errorf("Conductor: updateJobData: Failed to update job %s: %v", data.JobID, err)
			return nil
		}
		con.jobRepository.AddErrorLog(data.JobID, "error: invalid stage")
		return nil
	}

	if job.Artifacts == nil {
		job.Artifacts = make(map[string]models.Artifact)
	}
	if job.StageId < 3 {
		job.Artifacts[job.Meta[job.StageId]] = data.Artifact
	}
	job.StageId = stage_id
	if err := con.jobRepository.Update(data.JobID, job); err != nil {
		logger.Errorf("Conductor: updateJobData: Failed to update job %s: %v", data.JobID, err)
		return nil
	}

	con.notifyJobStatus(job, job.State)

	return job
}

func (con *conductor) getCurrentMutation(job *models.Job) (*models.Mutation, error) {
	query := map[string]interface{}{
		"job_id": job.Id.Hex(),
	}
	mutations, err := con.mutationRepository.GetAll(query)
	if err != nil {
		return nil, err
	}
	mutation := &models.Mutation{}
	if len(mutations) == 0 {
		mutation = &models.Mutation{
			Name:         "Mutation collection",
			JobId:        job.Id,
			InputProtein: job.InputProtein,
			Options:      job.Options[job.Meta[3]].(map[string]interface{}),
			Tool:         job.Meta[3],
			UserId:       job.UserId,
		}
		if err = con.mutationRepository.Create(mutation); err != nil {
			return nil, err
		}
	} else {
		mutation = mutations[0]
	}
	return mutation, nil
}

func (con *conductor) getCurrentQueryResult(job *models.Job) (*models.QueryResult, error) {
	query := map[string]interface{}{
		"job_id": job.Id,
	}

	queryResults, err := con.queryResultRepository.GetAll(query)
	if err != nil {
		return nil, err
	}
	queryResult := &models.QueryResult{}
	if len(queryResults) == 0 {
		queryResult = &models.QueryResult{
			JobId:        job.Id,
			InputProtein: job.InputProtein,
		}
		if err = con.queryResultRepository.Create(queryResult); err != nil {
			return nil, err
		}
	} else {
		queryResult = queryResults[0]
	}
	return queryResult, nil
}

func (con *conductor) updateQueryResultData(data Data) {
	job, err := con.jobRepository.FindById(data.JobID)
	if err != nil {
		logger.Errorf("Conductor: updateQueryResultData: Failed to find job %s: %v", data.JobID, err)
		return
	}
	query_result, err := con.queryResultRepository.FindById(data.QueryResultId)
	if err != nil {
		logger.Errorf("Conductor: updateQueryResultData: Failed to find query result %s: %v", data.QueryResultId, err)
		return
	}

	if data.Status == string(enum.JobStateFailed) {
		query_result.State = enum.QueryResultStateFailed
		logger.Infof("Conductor: updateQueryResultData: Query Result %s failed: %v", data.JobID, data.Error)
		if err := con.queryResultRepository.Update(data.QueryResultId, query_result); err != nil {
			logger.Errorf("Conductor: updateQueryResultData: Failed to update query result %s: %v", data.QueryResultId, err)
			return
		}
		job.State = enum.JobStateFailed
		if err := con.jobRepository.Update(data.JobID, job); err != nil {
			logger.Errorf("Conductor: updateQueryResultData: Failed to update job %s: %v", data.JobID, err)
			return
		}
		con.jobRepository.AddErrorLog(data.JobID, "Query Result error: "+data.Error)
		return
	}

	query_result.State = enum.QueryResultStateCompleted
	query_result.Result = data.QueryResult
	if err := con.queryResultRepository.Update(data.QueryResultId, query_result); err != nil {
		logger.Errorf("Conductor: updateQueryResultData: Failed to update mutation %s: %v", data.MutationID, err)
		return
	}
}

func (con *conductor) updateMutationData(data Data) enum.JobState {
	job, err := con.jobRepository.FindById(data.JobID)
	if err != nil {
		logger.Errorf("Conductor: updateMutationData: Failed to find job %s: %v", data.JobID, err)
		return ""
	}
	mutation, err := con.mutationRepository.FindById(data.MutationID)
	if err != nil {
		logger.Errorf("Conductor: updateMutationData: Failed to find mutation %s: %v", data.MutationID, err)
		return ""
	}

	if mutation.State == enum.MutationStateCompleted || mutation.State == enum.MutationStateFailed {
		logger.Warnf("Conductor: updateMutationData: JobID %s: ignoring result for mutation %s, it is already %s", data.JobID, data.MutationID, mutation.State)
		return ""
	}

	if data.Status == string(enum.JobStateFailed) {
		mutation.State = enum.MutationStateFailed
		logger.Infof("Conductor: updateMutationData: Mutation %s failed: %v", data.JobID, data.Error)
		if err := con.mutationRepository.Update(data.MutationID, mutation); err != nil {
			logger.Errorf("Conductor: updateMutationData: Failed to update mutation %s: %v", data.MutationID, err)
			return ""
		}
		job.State = enum.JobStateFailed
		if err := con.jobRepository.Update(data.JobID, job); err != nil {
			logger.Errorf("Conductor: updateMutationData: Failed to update job %s: %v", data.JobID, err)
			return ""
		}
		con.jobRepository.AddErrorLog(data.JobID, "Mutation error: "+data.Error)
		return enum.JobStateFailed
	}

	mutation.State = enum.MutationStateCompleted
	mutation.CompleteAt = time.Now()

	// An earlier delivery that stopped half way may have stored some results.
	// The mutation is not completed yet, so nothing (bookmarks, wet-lab scores)
	// can reference them; clear them so each sequence is stored exactly once.
	if err := con.mutationResultRepository.DeleteByMutationId(data.MutationID); err != nil {
		logger.Errorf("Conductor: updateMutationData: Failed to clear earlier results of mutation %s: %v", data.MutationID, err)
		return ""
	}

	// save each mutated sequence and its predicted score
	stored := make([]*models.MutationResult, 0, len(data.MutationResult))
	for protein_sequence, assay_score := range data.MutationResult {
		newMutationResult := &models.MutationResult{
			MutationId:        mutation.Id,
			JobId:             job.Id,
			UserId:            job.UserId,
			ProteinSequence:   protein_sequence,
			MutationPositions: findMutationPositions(protein_sequence, mutation.InputProtein),
			AssayScore:        assay_score,
			IsBookmark:        false,
		}
		if err := con.mutationResultRepository.Create(newMutationResult); err != nil {
			logger.Errorf("Conductor: updateMutationData: Failed to create new mutation result for mutation %s: %v", data.MutationID, err)
			return ""
		}
		stored = append(stored, newMutationResult)
	}

	if err := con.mutationRepository.Update(data.MutationID, mutation); err != nil {
		logger.Errorf("Conductor: updateMutationData: Failed to update mutation %s: %v", data.MutationID, err)
		return ""
	}

	job.RunTime["mutation"] = models.StageRunTime{StartTime: job.RunTime["mutation"].StartTime, EndTime: time.Now()}
	metrics.ObserveStage("mutation", job.RunTime["mutation"])
	state, evaluate := afterMutation(job, mutation)
	job.State = state
	if job.State == enum.JobStateCompleted && mutation.RunId == 1 {
		job.CompleteAt = time.Now()
	}
	if err := con.jobRepository.Update(data.JobID, job); err != nil {
		logger.Errorf("Conductor: updateMutationData: Failed to update job %s : %v", data.JobID, err)
		return ""
	}
	if state == enum.JobStatePending {
		con.markEvaluationPending(data.JobID)
	}
	if evaluate {
		if err := con.beginEvaluation(job, mutation, stored); err != nil {
			logger.Errorf("Conductor: updateMutationData: Failed to update job %s : %v", data.JobID, err)
			return ""
		}
	}
	return job.State
}

func (con *conductor) sendJobToPipelineComponent(stageId int, tool string, request PipelineRequest) error {
	ctx := context.Background()

	reqBody, err := json.Marshal(request)

	if err != nil {
		return err
	}

	var jobStage string
	switch stageId {
	case 0:
		jobStage = "query"
	case 1:
		jobStage = "evotune"
	case 2:
		jobStage = "fittop"
	case 3:
		jobStage = "mutation"
	}

	routingKey := strings.Join([]string{jobStage, tool}, ".")

	err = con.publisher.PublishWithTopic(ctx, routingKey, reqBody)

	if err != nil {
		return err
	}

	logger.Infof("Conductor: job sent to exchange with topic %s", routingKey)

	return nil
}

func getNextStage(job models.Job, data Data) (state enum.JobState, stage_id int) {
	switch data.StageID {
	case 0:
		if job.RunType == "auto" {
			return enum.JobStateOnGoing, 1
		}
		return enum.JobStatePending, 1
	case 1:
		if job.LabResult.Total == 0 {
			return enum.JobStateFailed, 2
		}
		if job.RunType == "auto" {
			return enum.JobStateOnGoing, 2
		}
		return enum.JobStatePending, 2
	case 2:
		if job.RunType == "auto" {
			return enum.JobStateOnGoing, 3
		}
		return enum.JobStatePending, 3
	case 3:
		return enum.JobStateCompleted, 3
	default:
		return enum.JobStateFailed, data.StageID
	}
}

func shouldNotify(job *models.Job, state enum.JobState) bool {
	if !job.IsNotificationOn || state == enum.JobStateOnGoing {
		return false
	}
	if job.RunType != "auto" {
		return true
	}
	return state == enum.JobStateCompleted || state == enum.JobStateFailed
}

func (con *conductor) notifyJobStatus(job *models.Job, state enum.JobState) {
	if !shouldNotify(job, state) || job.StageId >= len(job.Meta) {
		return
	}
	con.sendJobStatusNotificationEmail(job.UserId, job.Id.Hex(), job.Name, state, job.StageId, job.Meta[job.StageId])
}

func (con *conductor) sendJobStatusNotificationEmail(userID string, jobID string, jobName string, jobState enum.JobState, stageID int, stageName string) {
	ctx := context.Background()

	message := map[string]string{
		"user_id":    userID,
		"job_id":     jobID,
		"job_name":   jobName,
		"job_state":  string(jobState),
		"stage_id":   fmt.Sprintf("%d", stageID),
		"stage_name": stageName,
	}
	reqBody, err := json.Marshal(message)

	if err != nil {
		logger.Errorf("Conductor: Error marshal email notification message: %v", err)
		return
	}

	err = con.publisher.PublishDefaultExchange(ctx, "job_status_email_notification", reqBody)
	if err != nil {
		logger.Errorf("Conductor: Error sending email notification message: %v", err)
		return
	}
	logger.Infof("Conductor: Job status notification sent")
}

func findMutationPositions(proteinSequence string, inputProtein string) []string {
	mutationPositions := []string{}
	for i := 0; i < len(proteinSequence) && i < len(inputProtein); i++ {
		if proteinSequence[i] != inputProtein[i] {
			mutationPositions = append(mutationPositions, fmt.Sprintf("%c%d%c", inputProtein[i], i+1, proteinSequence[i]))
		}
	}
	return mutationPositions
}
