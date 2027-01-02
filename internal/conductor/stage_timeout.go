package conductor

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/protengplus/proteng-conductor/internal/logger"
	"github.com/protengplus/proteng-conductor/models"
	"github.com/protengplus/proteng-conductor/models/enum"
)

const stageSweepInterval = time.Minute

var stageNames = []string{"query", "evotune", "fittop", "mutation"}

// defaultStageTimeouts is how long a stage may run without a result
var defaultStageTimeouts = map[string]time.Duration{
	"query":    120 * time.Minute,
	"evotune":  180 * time.Minute,
	"fittop":   60 * time.Minute,
	"mutation": 180 * time.Minute,
}

// parseStageTimeouts reads a spec of `stage=duration` pairs eg. query=30m or fittop=2h etc. over the defaults
func parseStageTimeouts(spec string) map[string]time.Duration {
	timeouts := make(map[string]time.Duration, len(defaultStageTimeouts))
	for stage, timeout := range defaultStageTimeouts {
		timeouts[stage] = timeout
	}
	for _, entry := range strings.Split(spec, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		stage, value, found := strings.Cut(entry, "=")
		stage = strings.TrimSpace(stage)
		if _, known := timeouts[stage]; !found || !known {
			logger.Warnf("Conductor: STAGE_TIMEOUTS: ignoring entry %q", entry)
			continue
		}
		timeout, err := time.ParseDuration(strings.TrimSpace(value))
		if err != nil || timeout <= 0 {
			logger.Warnf("Conductor: STAGE_TIMEOUTS: ignoring entry %q: need a duration above zero", entry)
			continue
		}
		timeouts[stage] = timeout
	}
	return timeouts
}

func WithStageTimeouts(spec string) Option {
	return func(con *conductor) {
		con.stageTimeouts = parseStageTimeouts(spec)
	}
}

// stageName returns the run time key of a stage id
func stageName(stageID int) (string, bool) {
	if stageID < 0 || stageID >= len(stageNames) {
		return "", false
	}
	return stageNames[stageID], true
}

// shortestStageTimeout is the cutoff for the sweeper reads jobs
func (con *conductor) shortestStageTimeout() time.Duration {
	shortest := time.Duration(0)
	for _, timeout := range con.stageTimeouts {
		if shortest == 0 || timeout < shortest {
			shortest = timeout
		}
	}
	return shortest
}

// RunStageSweeper fails jobs whose current stage got no result in time until ctx ends
func (con *conductor) RunStageSweeper(ctx context.Context) {
	if con.jobRepository == nil || con.shortestStageTimeout() == 0 {
		return
	}
	ticker := time.NewTicker(stageSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if err := con.sweepStaleStages(now); err != nil {
				logger.Errorf("Conductor: stage sweeper: %v", err)
			}
		}
	}
}

// sweepStaleStages judges every ongoing job that looks stale against the limit of its own stage
func (con *conductor) sweepStaleStages(now time.Time) error {
	jobs, err := con.jobRepository.FindStaleOngoing(now.Add(-con.shortestStageTimeout()))
	if err != nil {
		return fmt.Errorf("find stale ongoing jobs: %w", err)
	}
	for _, job := range jobs {
		con.failStaleStage(job, now)
	}
	return nil
}

// failStaleStage fails one job whose current stage ran past its limit
func (con *conductor) failStaleStage(job *models.Job, now time.Time) {
	stage, ok := stageName(job.StageId)
	if !ok {
		logger.Warnf("Conductor: stage sweeper: job %s: unknown stage %d", job.Id.Hex(), job.StageId)
		return
	}
	timeout, ok := con.stageTimeouts[stage]
	if !ok || timeout <= 0 {
		return
	}
	runTime := job.RunTime[stage]
	if !runTime.EndTime.IsZero() {
		return
	}
	startedAt := runTime.StartTime
	if startedAt.IsZero() {
		startedAt = job.UpdatedAt
	}
	if startedAt.IsZero() || now.Sub(startedAt) < timeout {
		return
	}

	job.State = enum.JobStateFailed
	if err := con.jobRepository.Update(job.Id.Hex(), job); err != nil {
		logger.Errorf("Conductor: stage sweeper: job %s: update: %v", job.Id.Hex(), err)
		return
	}
	con.jobRepository.AddErrorLog(job.Id.Hex(), fmt.Sprintf(
		"error: the %s stage got no result within %s; the stage may still be running, check it before retrying",
		stage, timeout))
	logger.Warnf("Conductor: stage sweeper: job %s: failed, stage %s ran past %s", job.Id.Hex(), stage, timeout)
	con.notifyJobStatus(job, enum.JobStateFailed)
}
