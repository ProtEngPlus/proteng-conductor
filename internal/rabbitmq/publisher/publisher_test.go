package publisher

import (
	"context"
	"errors"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
)

type fakeConfirmation struct {
	acked bool
	block bool
}

func (f fakeConfirmation) WaitContext(ctx context.Context) (bool, error) {
	if f.block {
		<-ctx.Done()
		return false, ctx.Err()
	}
	return f.acked, nil
}

func TestWaitForConfirm(t *testing.T) {
	t.Parallel()

	t.Run("returns nil when broker acks", func(tt *testing.T) {
		err := waitForConfirm(context.Background(), fakeConfirmation{acked: true}, time.Second)
		assert.NoError(tt, err)
	})

	t.Run("returns error when broker nacks", func(tt *testing.T) {
		err := waitForConfirm(context.Background(), fakeConfirmation{acked: false}, time.Second)
		assert.Error(tt, err)
	})

	t.Run("returns deadline error when broker does not answer", func(tt *testing.T) {
		start := time.Now()
		err := waitForConfirm(context.Background(), fakeConfirmation{block: true}, 50*time.Millisecond)
		assert.True(tt, errors.Is(err, context.DeadlineExceeded))
		assert.Less(tt, time.Since(start), time.Second)
	})
}

// the names must match the queue and binding key in proteng-kubeflow
func TestEvaluationPluginNames(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "evaluation_mock_queue", EvaluationPluginQueue("mock"))
	assert.Equal(t, "evaluation.mock", EvaluationRoutingKey("mock"))
}

// the queue names must match the consumers in proteng-kubeflow
func TestStageQueue(t *testing.T) {
	t.Parallel()

	queues := map[string]string{
		"query.blast":       "blast_queue",
		"query.mmseqs2":     "mmseqs2_queue",
		"evotune.unirep":    "evotune_queue",
		"evotune.esm":       "evotune_ESM_queue",
		"fittop.ridgecv":    "fittop_queue",
		"mutation.mutation": "mutation_queue",
	}

	for routingKey, want := range queues {
		got, ok := StageQueue(routingKey)
		assert.True(t, ok, routingKey)
		assert.Equal(t, want, got, routingKey)
	}

	t.Run("a tool no service listens for has no queue", func(tt *testing.T) {
		_, ok := StageQueue("evotune.unknown")
		assert.False(tt, ok)
	})
}

func TestReturnedError(t *testing.T) {
	t.Parallel()

	t.Run("returns nil when the broker kept the message", func(tt *testing.T) {
		returns := make(chan amqp.Return, 1)
		assert.NoError(tt, returnedError(returns, "query.blast"))
	})

	t.Run("returns an error when the broker sent the message back", func(tt *testing.T) {
		returns := make(chan amqp.Return, 1)
		returns <- amqp.Return{ReplyCode: 312, ReplyText: "NO_ROUTE"}

		err := returnedError(returns, "query.blast")
		assert.ErrorContains(tt, err, "query.blast")
		assert.ErrorContains(tt, err, "NO_ROUTE")
	})
}
