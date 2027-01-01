package conductor

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/protengplus/proteng-conductor/models"
	"github.com/protengplus/proteng-conductor/models/enum"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func staleStageJob(stageID int, startedAt time.Time) *models.Job {
	job := &models.Job{
		Id:               primitive.NewObjectID(),
		Name:             "test job",
		UserId:           "user-1",
		State:            enum.JobStateOnGoing,
		StageId:          stageID,
		Meta:             []string{"blast", "unirep", "ridgecv", "mutation"},
		RunType:          "auto",
		IsNotificationOn: true,
		RunTime:          map[string]models.StageRunTime{},
		UpdatedAt:        startedAt,
	}
	if stage, ok := stageName(stageID); ok {
		job.RunTime[stage] = models.StageRunTime{StartTime: startedAt}
	}
	return job
}

func TestSweepStaleStages(t *testing.T) {
	now := time.Now()

	t.Run("a stage past its limit fails the job", func(tt *testing.T) {
		con, deps, finish := newTestConductor(tt)
		defer finish()

		job := staleStageJob(0, now.Add(-121*time.Minute))
		deps.jobRepository.EXPECT().FindStaleOngoing(gomock.Any()).Return([]*models.Job{job}, nil)
		deps.jobRepository.EXPECT().Update(job.Id.Hex(), job).Return(nil)
		deps.jobRepository.EXPECT().AddErrorLog(job.Id.Hex(), gomock.Any()).
			DoAndReturn(func(_ string, content string) error {
				require.Contains(tt, content, "error: the query stage got no result within 2h0m0s")
				return nil
			})
		expectStatusEmail(tt, deps, enum.JobStateFailed)

		require.NoError(tt, con.sweepStaleStages(now))
		require.Equal(tt, enum.JobStateFailed, job.State)
	})

	t.Run("a stage inside its limit is left alone", func(tt *testing.T) {
		con, deps, finish := newTestConductor(tt)
		defer finish()

		job := staleStageJob(0, now.Add(-119*time.Minute))
		deps.jobRepository.EXPECT().FindStaleOngoing(gomock.Any()).Return([]*models.Job{job}, nil)

		require.NoError(tt, con.sweepStaleStages(now))
		require.Equal(tt, enum.JobStateOnGoing, job.State)
	})

	t.Run("each stage is judged by its own limit", func(tt *testing.T) {
		con, deps, finish := newTestConductor(tt)
		defer finish()

		// 70 minutes is past fittop's 60m and inside evotune's 180m
		fittop := staleStageJob(2, now.Add(-70*time.Minute))
		evotune := staleStageJob(1, now.Add(-70*time.Minute))
		deps.jobRepository.EXPECT().FindStaleOngoing(gomock.Any()).
			Return([]*models.Job{fittop, evotune}, nil)
		deps.jobRepository.EXPECT().Update(fittop.Id.Hex(), fittop).Return(nil)
		deps.jobRepository.EXPECT().AddErrorLog(fittop.Id.Hex(), gomock.Any()).Return(nil)
		expectStatusEmail(tt, deps, enum.JobStateFailed)

		require.NoError(tt, con.sweepStaleStages(now))
		require.Equal(tt, enum.JobStateFailed, fittop.State)
		require.Equal(tt, enum.JobStateOnGoing, evotune.State)
	})

	t.Run("a finished stage belongs to the evaluation sweeper", func(tt *testing.T) {
		con, deps, finish := newTestConductor(tt)
		defer finish()

		job := staleStageJob(3, now.Add(-200*time.Minute))
		job.RunTime["mutation"] = models.StageRunTime{
			StartTime: now.Add(-200 * time.Minute),
			EndTime:   now.Add(-190 * time.Minute),
		}
		deps.jobRepository.EXPECT().FindStaleOngoing(gomock.Any()).Return([]*models.Job{job}, nil)

		require.NoError(tt, con.sweepStaleStages(now))
		require.Equal(tt, enum.JobStateOnGoing, job.State)
	})

	t.Run("a job with no start time falls back to its last write", func(tt *testing.T) {
		con, deps, finish := newTestConductor(tt)
		defer finish()

		job := staleStageJob(0, now.Add(-121*time.Minute))
		job.RunTime = map[string]models.StageRunTime{}
		deps.jobRepository.EXPECT().FindStaleOngoing(gomock.Any()).Return([]*models.Job{job}, nil)
		deps.jobRepository.EXPECT().Update(job.Id.Hex(), job).Return(nil)
		deps.jobRepository.EXPECT().AddErrorLog(job.Id.Hex(), gomock.Any()).Return(nil)
		expectStatusEmail(tt, deps, enum.JobStateFailed)

		require.NoError(tt, con.sweepStaleStages(now))
		require.Equal(tt, enum.JobStateFailed, job.State)
	})

	t.Run("a job with no time at all is left alone", func(tt *testing.T) {
		con, deps, finish := newTestConductor(tt)
		defer finish()

		job := staleStageJob(0, time.Time{})
		job.RunTime = map[string]models.StageRunTime{}
		deps.jobRepository.EXPECT().FindStaleOngoing(gomock.Any()).Return([]*models.Job{job}, nil)

		require.NoError(tt, con.sweepStaleStages(now))
		require.Equal(tt, enum.JobStateOnGoing, job.State)
	})

	t.Run("an unknown stage id is skipped", func(tt *testing.T) {
		con, deps, finish := newTestConductor(tt)
		defer finish()

		job := staleStageJob(0, now.Add(-200*time.Minute))
		job.StageId = 9
		deps.jobRepository.EXPECT().FindStaleOngoing(gomock.Any()).Return([]*models.Job{job}, nil)

		require.NoError(tt, con.sweepStaleStages(now))
		require.Equal(tt, enum.JobStateOnGoing, job.State)
	})

	t.Run("a failed update leaves the error log alone", func(tt *testing.T) {
		con, deps, finish := newTestConductor(tt)
		defer finish()

		job := staleStageJob(0, now.Add(-121*time.Minute))
		deps.jobRepository.EXPECT().FindStaleOngoing(gomock.Any()).Return([]*models.Job{job}, nil)
		deps.jobRepository.EXPECT().Update(job.Id.Hex(), job).Return(errors.New("mongo is down"))

		require.NoError(tt, con.sweepStaleStages(now))
	})

	t.Run("a failed read is reported", func(tt *testing.T) {
		con, deps, finish := newTestConductor(tt)
		defer finish()

		deps.jobRepository.EXPECT().FindStaleOngoing(gomock.Any()).
			Return(nil, errors.New("mongo is down"))

		require.ErrorContains(tt, con.sweepStaleStages(now), "find stale ongoing jobs")
	})

	t.Run("the cutoff is the shortest limit", func(tt *testing.T) {
		con, deps, finish := newTestConductor(tt)
		defer finish()

		deps.jobRepository.EXPECT().FindStaleOngoing(gomock.Any()).
			DoAndReturn(func(updatedBefore time.Time) ([]*models.Job, error) {
				require.WithinDuration(tt, now.Add(-60*time.Minute), updatedBefore, time.Second)
				return nil, nil
			})

		require.NoError(tt, con.sweepStaleStages(now))
	})
}

func TestParseStageTimeouts(t *testing.T) {
	t.Run("an empty spec keeps every default", func(tt *testing.T) {
		require.Equal(tt, defaultStageTimeouts, parseStageTimeouts(""))
	})

	t.Run("a named stage is overridden", func(tt *testing.T) {
		timeouts := parseStageTimeouts("query=3m, fittop=2h")
		require.Equal(tt, 3*time.Minute, timeouts["query"])
		require.Equal(tt, 2*time.Hour, timeouts["fittop"])
		require.Equal(tt, defaultStageTimeouts["evotune"], timeouts["evotune"])
	})

	t.Run("an unusable entry keeps its default", func(tt *testing.T) {
		timeouts := parseStageTimeouts("query=later,nostage=5m,evotune,fittop=0s,mutation=-1m")
		require.Equal(tt, defaultStageTimeouts["query"], timeouts["query"])
		require.Equal(tt, defaultStageTimeouts["evotune"], timeouts["evotune"])
		require.Equal(tt, defaultStageTimeouts["fittop"], timeouts["fittop"])
		require.Equal(tt, defaultStageTimeouts["mutation"], timeouts["mutation"])
		require.NotContains(tt, timeouts, "nostage")
	})
}

func TestWithStageTimeouts(t *testing.T) {
	con, _, finish := newTestConductor(t)
	defer finish()

	WithStageTimeouts("query=3m")(con)
	require.Equal(t, 3*time.Minute, con.stageTimeouts["query"])
	require.Equal(t, 3*time.Minute, con.shortestStageTimeout())
}

func TestStageName(t *testing.T) {
	for id, want := range stageNames {
		name, ok := stageName(id)
		require.True(t, ok)
		require.Equal(t, want, name)
	}
	for _, id := range []int{-1, len(stageNames), EvaluationStageID} {
		_, ok := stageName(id)
		require.False(t, ok)
	}
}

func TestRunStageSweeperStopsWithContext(t *testing.T) {
	con, _, finish := newTestConductor(t)
	defer finish()

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		con.RunStageSweeper(ctx)
		close(stopped)
	}()
	cancel()

	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the stage sweeper did not stop with its context")
	}
}
