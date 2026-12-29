// Package metrics declares the Prometheus metrics of conductor
package metrics

import (
	"context"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/protengplus/proteng-conductor/internal/logger"
	"github.com/protengplus/proteng-conductor/models"
	"github.com/protengplus/proteng-conductor/models/enum"
)

var stageBuckets = []float64{30, 60, 120, 300, 600, 900, 1800, 2700, 3600, 7200, 14400}
var httpBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}

var (
	httpRequestDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "proteng",
		Subsystem: "conductor",
		Name:      "http_request_duration_seconds",
		Help:      "Duration of HTTP requests handled by the conductor",
		Buckets:   httpBuckets,
	}, []string{"method", "path", "status"})

	jobs = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "proteng",
		Name:      "jobs",
		Help:      "Number of jobs by state",
	}, []string{"state"})

	evaluationRuns = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "proteng",
		Name:      "evaluation_runs",
		Help:      "Number of evaluation runs by state",
	}, []string{"state"})

	stageDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "proteng",
		Name:      "stage_duration_seconds",
		Help:      "Time a pipeline stage took from its start to its end",
		Buckets:   stageBuckets,
	}, []string{"stage"})
)

func init() {
	prometheus.MustRegister(httpRequestDuration, jobs, evaluationRuns, stageDuration)
}

func Handler() gin.HandlerFunc {
	h := promhttp.Handler()
	return func(c *gin.Context) {
		h.ServeHTTP(c.Writer, c.Request)
	}
}

func Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()

		// the matched route, never the URL, so an id in the path cannot create a new label
		path := c.FullPath()
		if path == "" {
			path = "unmatched"
		}
		httpRequestDuration.
			WithLabelValues(c.Request.Method, path, strconv.Itoa(c.Writer.Status())).
			Observe(time.Since(start).Seconds())
	}
}

func ObserveStage(stage string, run models.StageRunTime) {
	if run.StartTime.IsZero() || run.EndTime.IsZero() {
		return
	}
	seconds := run.EndTime.Sub(run.StartTime).Seconds()
	if seconds < 0 {
		return
	}
	stageDuration.WithLabelValues(stage).Observe(seconds)
}

type StateCounter interface {
	CountByState() (map[string]int64, error)
}

func SetJobs(counts map[string]int64) {
	// every known state stays on the gauge so one that drops to zero does not keep its last value
	known := []string{
		string(enum.JobStateCreated),
		string(enum.JobStatePending),
		string(enum.JobStateOnGoing),
		string(enum.JobStateCompleted),
		string(enum.JobStateFailed),
	}
	setGauge(jobs, known, counts)
}

func SetEvaluationRuns(counts map[string]int64) {
	known := []string{
		string(models.EvaluationPending),
		string(models.EvaluationOngoing),
		string(models.EvaluationCompleted),
		string(models.EvaluationFailed),
	}
	setGauge(evaluationRuns, known, counts)
}

func setGauge(gauge *prometheus.GaugeVec, known []string, counts map[string]int64) {
	for _, state := range known {
		gauge.WithLabelValues(state).Set(float64(counts[state]))
	}
	for state, count := range counts {
		gauge.WithLabelValues(state).Set(float64(count))
	}
}

func RunStateCollector(ctx context.Context, interval time.Duration, jobCounter, evaluationCounter StateCounter) {
	collectStates(jobCounter, evaluationCounter)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			collectStates(jobCounter, evaluationCounter)
		}
	}
}

func collectStates(jobCounter, evaluationCounter StateCounter) {
	if jobCounter != nil {
		counts, err := jobCounter.CountByState()
		if err != nil {
			logger.Errorf("Metrics: failed to count jobs by state: %v", err)
		} else {
			SetJobs(counts)
		}
	}
	if evaluationCounter != nil {
		counts, err := evaluationCounter.CountByState()
		if err != nil {
			logger.Errorf("Metrics: failed to count evaluation runs by state: %v", err)
		} else {
			SetEvaluationRuns(counts)
		}
	}
}
