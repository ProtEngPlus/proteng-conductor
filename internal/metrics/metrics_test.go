package metrics

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	"github.com/protengplus/proteng-conductor/internal/logger"
	"github.com/protengplus/proteng-conductor/models"
)

func TestMain(m *testing.M) {
	logger.InitZap()
	os.Exit(m.Run())
}

type stubCounter struct {
	counts map[string]int64
	err    error
	calls  int
}

func (s *stubCounter) CountByState() (map[string]int64, error) {
	s.calls++
	return s.counts, s.err
}

func newRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(Middleware())
	r.GET("/jobs/:id", func(c *gin.Context) { c.Status(http.StatusOK) })
	return r
}

func do(r *gin.Engine, path string) {
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
}

func sampleCount(t *testing.T, labels ...string) uint64 {
	t.Helper()
	observer, err := httpRequestDuration.GetMetricWithLabelValues(labels...)
	require.NoError(t, err)
	metric, ok := observer.(prometheus.Metric)
	require.True(t, ok)
	written := &dto.Metric{}
	require.NoError(t, metric.Write(written))
	return written.GetHistogram().GetSampleCount()
}

func TestMiddlewareLabelsTheMatchedRoute(t *testing.T) {
	httpRequestDuration.Reset()
	r := newRouter()

	do(r, "/jobs/6ace642b5a7fb80ad50b5a5d")
	do(r, "/jobs/000000000000000000000000")

	require.Equal(t, 1, testutil.CollectAndCount(httpRequestDuration))
	require.Equal(t, uint64(2), sampleCount(t, http.MethodGet, "/jobs/:id", "200"))
}

func TestMiddlewareKeepsUnmatchedPathsOnOneLabel(t *testing.T) {
	httpRequestDuration.Reset()
	r := newRouter()

	do(r, "/not-a-route")
	do(r, "/another-missing-route")

	require.Equal(t, 1, testutil.CollectAndCount(httpRequestDuration))
	require.Equal(t, uint64(2), sampleCount(t, http.MethodGet, "unmatched", "404"))
}

func TestHandlerServesTheRegisteredMetrics(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/metrics", Handler())
	SetJobs(map[string]int64{"ONGOING": 1})

	recorder := httptest.NewRecorder()
	r.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Body.String(), "proteng_jobs")
}

func TestObserveStage(t *testing.T) {
	start := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

	t.Run("records the time between start and end", func(t *testing.T) {
		stageDuration.Reset()
		ObserveStage("query", models.StageRunTime{StartTime: start, EndTime: start.Add(9 * time.Minute)})
		require.Equal(t, 1, testutil.CollectAndCount(stageDuration))
	})

	t.Run("skips a stage that never started or never ended", func(t *testing.T) {
		stageDuration.Reset()
		ObserveStage("query", models.StageRunTime{EndTime: start})
		ObserveStage("query", models.StageRunTime{StartTime: start})
		require.Equal(t, 0, testutil.CollectAndCount(stageDuration))
	})

	t.Run("skips an end that comes before its start", func(t *testing.T) {
		stageDuration.Reset()
		ObserveStage("query", models.StageRunTime{StartTime: start, EndTime: start.Add(-time.Minute)})
		require.Equal(t, 0, testutil.CollectAndCount(stageDuration))
	})
}

func TestSetJobsKeepsEveryKnownState(t *testing.T) {
	jobs.Reset()

	SetJobs(map[string]int64{"COMPLETED": 42, "FAILED": 7})

	require.Equal(t, 5, testutil.CollectAndCount(jobs))
	require.Equal(t, 42.0, testutil.ToFloat64(jobs.WithLabelValues("COMPLETED")))
	require.Equal(t, 0.0, testutil.ToFloat64(jobs.WithLabelValues("ONGOING")))
}

func TestSetEvaluationRunsKeepsEveryKnownState(t *testing.T) {
	evaluationRuns.Reset()

	SetEvaluationRuns(map[string]int64{"ONGOING": 3})

	require.Equal(t, 4, testutil.CollectAndCount(evaluationRuns))
	require.Equal(t, 3.0, testutil.ToFloat64(evaluationRuns.WithLabelValues("ONGOING")))
	require.Equal(t, 0.0, testutil.ToFloat64(evaluationRuns.WithLabelValues("FAILED")))
}

func TestRunStateCollectorPublishesOnceThenStops(t *testing.T) {
	jobs.Reset()
	evaluationRuns.Reset()
	jobCounter := &stubCounter{counts: map[string]int64{"ONGOING": 1}}
	evaluationCounter := &stubCounter{counts: map[string]int64{"COMPLETED": 2}}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	RunStateCollector(ctx, time.Hour, jobCounter, evaluationCounter)

	require.Equal(t, 1, jobCounter.calls)
	require.Equal(t, 1, evaluationCounter.calls)
	require.Equal(t, 1.0, testutil.ToFloat64(jobs.WithLabelValues("ONGOING")))
	require.Equal(t, 2.0, testutil.ToFloat64(evaluationRuns.WithLabelValues("COMPLETED")))
}

func TestRunStateCollectorKeepsTheLastValueWhenACountFails(t *testing.T) {
	jobs.Reset()
	SetJobs(map[string]int64{"ONGOING": 5})
	jobCounter := &stubCounter{err: errors.New("mongo is down")}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	RunStateCollector(ctx, time.Hour, jobCounter, nil)

	require.Equal(t, 5.0, testutil.ToFloat64(jobs.WithLabelValues("ONGOING")))
}
