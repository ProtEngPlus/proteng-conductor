package publisher

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/protengplus/proteng-conductor/config"
	"github.com/protengplus/proteng-conductor/internal/logger"

	amqp "github.com/rabbitmq/amqp091-go"
)

const confirmTimeout = 5 * time.Second

//go:generate mockgen -source=publisher.go -destination=mock_publisher/mock_publisher.go -package=mock_publisher

type publisher struct {
	mu   sync.Mutex
	conn *amqp.Connection
}

type Publisher interface {
	PublishDefaultExchange(ctx context.Context, queueName string, body []byte) error
	PublishWithTopic(ctx context.Context, routingKey string, body []byte) error
	PublishToEvaluationPlugin(ctx context.Context, plugin string, body []byte) error
}

// ErrNoPluginConsumer means the plugin queue exists but nobody is reading it
var ErrNoPluginConsumer = errors.New("no consumer on the evaluation plugin queue")

// ErrNoStageConsumer means the stage queue exists but no worker is reading it
var ErrNoStageConsumer = errors.New("error: no worker is running for this stage, so it could not start. Ask the team to start it, then run the stage again")

// ErrUnknownStageQueue means this stage and tool have no queue in the pipeline
var ErrUnknownStageQueue = errors.New("error: this stage and tool have no queue in the pipeline")

// stageQueues maps a routing key to the queue its consumer declares for itself
// the names are not derived from the key, so they must stay in step with proteng-kubeflow
var stageQueues = map[string]string{
	"query.blast":       "blast_queue",
	"query.mmseqs2":     "mmseqs2_queue",
	"evotune.unirep":    "evotune_queue",
	"evotune.esm":       "evotune_ESM_queue",
	"fittop.ridgecv":    "fittop_queue",
	"mutation.mutation": "mutation_queue",
}

// StageQueue returns the queue bound to a stage routing key
func StageQueue(routingKey string) (string, bool) {
	name, ok := stageQueues[routingKey]
	return name, ok
}

// EvaluationPluginQueue is the queue name the plugin consumer declares for itself
func EvaluationPluginQueue(plugin string) string {
	return "evaluation_" + plugin + "_queue"
}

// EvaluationRoutingKey is the routing key the plugin consumer binds its queue to
func EvaluationRoutingKey(plugin string) string {
	return "evaluation." + plugin
}

func NewPublisher() Publisher {
	return &publisher{}
}

func (p *publisher) newConnection() error {
	amqpURL := config.Config.RabbitMqUrl

	conn, err := amqp.Dial(amqpURL)
	if err != nil {
		return err
	}
	p.conn = conn
	return nil
}

func (p *publisher) ensureConnection() (*amqp.Connection, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.conn != nil && !p.conn.IsClosed() {
		return p.conn, nil
	}
	if p.conn != nil {
		logger.Errorf("Publisher: connection closed, reconnecting")
	}
	if err := p.newConnection(); err != nil {
		return nil, err
	}
	return p.conn, nil
}

func (p *publisher) PublishDefaultExchange(ctx context.Context, queueName string, body []byte) error {
	conn, err := p.ensureConnection()
	if err != nil {
		return err
	}

	ch, err := conn.Channel()
	if err != nil {
		return err
	}

	defer ch.Close()

	if err := ch.Confirm(false); err != nil {
		return err
	}

	q, err := ch.QueueDeclare(
		queueName, // name
		true,      // durable
		false,     // delete when unused
		false,     // exclusive
		false,     // no-wait
		nil,       // arguments
	)
	if err != nil {
		return err
	}

	dc, err := ch.PublishWithDeferredConfirmWithContext(
		ctx,
		"",     // exchange
		q.Name, // routing key
		false,  // mandatory
		false,  // immediate
		amqp.Publishing{
			ContentType:  "text/plain",
			DeliveryMode: amqp.Persistent,
			Body:         body,
		})
	if err != nil {
		return err
	}

	return waitForConfirm(ctx, dc, confirmTimeout)
}

func (p *publisher) PublishWithTopic(ctx context.Context, routingKey string, body []byte) error {
	queueName, ok := StageQueue(routingKey)
	if !ok {
		return fmt.Errorf("%w: %s", ErrUnknownStageQueue, routingKey)
	}

	return p.publishToDeclaredQueue(ctx, queueName, routingKey, body, ErrNoStageConsumer)
}

// PublishToEvaluationPlugin sends a run to one evaluation plugin
func (p *publisher) PublishToEvaluationPlugin(ctx context.Context, plugin string, body []byte) error {
	return p.publishToDeclaredQueue(
		ctx,
		EvaluationPluginQueue(plugin),
		EvaluationRoutingKey(plugin),
		body,
		ErrNoPluginConsumer,
	)
}

// publishToDeclaredQueue declares the consumer's queue, binds it and fails when the message cannot reach a consumer
// the queue arguments must match the consumer in proteng-kubeflow or the broker answers 406
func (p *publisher) publishToDeclaredQueue(
	ctx context.Context,
	queueName string,
	routingKey string,
	body []byte,
	noConsumer error,
) error {
	conn, err := p.ensureConnection()
	if err != nil {
		return err
	}

	ch, err := conn.Channel()
	if err != nil {
		return err
	}

	defer ch.Close()

	if err := ch.Confirm(false); err != nil {
		return err
	}

	err = ch.ExchangeDeclare(
		"logs_topic", // name
		"topic",      // type
		false,        // durable
		false,        // auto-deleted
		false,        // internal
		false,        // no-wait
		nil,          // arguments
	)
	if err != nil {
		return err
	}

	q, err := ch.QueueDeclare(
		queueName, // name
		true,      // durable
		false,     // delete when unused
		false,     // exclusive
		false,     // no-wait
		amqp.Table{"x-single-active-consumer": true}, // arguments
	)
	if err != nil {
		return err
	}

	if err := ch.QueueBind(q.Name, routingKey, "logs_topic", false, nil); err != nil {
		return err
	}

	if q.Consumers == 0 {
		return fmt.Errorf("%w: %s", noConsumer, q.Name)
	}

	returns := ch.NotifyReturn(make(chan amqp.Return, 1))

	dc, err := ch.PublishWithDeferredConfirmWithContext(
		ctx,
		"logs_topic", // exchange
		routingKey,   // routing key
		true,         // mandatory
		false,        // immediate
		amqp.Publishing{
			ContentType:  "text/plain",
			DeliveryMode: amqp.Persistent,
			Body:         body,
		})
	if err != nil {
		return err
	}

	if err := waitForConfirm(ctx, dc, confirmTimeout); err != nil {
		return err
	}

	return returnedError(returns, routingKey)
}

// returnedError reports a message the broker sent back because no queue took it
func returnedError(returns <-chan amqp.Return, routingKey string) error {
	select {
	case ret := <-returns:
		return fmt.Errorf("broker returned the message for %s: %d %s", routingKey, ret.ReplyCode, ret.ReplyText)
	default:
		return nil
	}
}

type confirmation interface {
	WaitContext(ctx context.Context) (bool, error)
}

// waitForConfirm returns nil when broker acked the publish before timeout
func waitForConfirm(ctx context.Context, c confirmation, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	acked, err := c.WaitContext(ctx)
	if err != nil {
		return fmt.Errorf("wait for publish confirm: %w", err)
	}
	if !acked {
		return errors.New("broker nacked the published message")
	}
	return nil
}
