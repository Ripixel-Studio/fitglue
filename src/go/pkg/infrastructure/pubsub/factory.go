package pubsub

import (
	"context"
	"fmt"

	"github.com/cloudevents/sdk-go/v2/event"
	"github.com/fitglue/server/src/go/internal/infra"
	"github.com/fitglue/server/src/go/pkg/infrastructure/localqueue"
)

// Publisher is what the services publish through. On the box it is the
// SQLite queue (localqueue); tests substitute fakes.
type Publisher interface {
	PublishCloudEvent(ctx context.Context, topic string, e event.Event) (string, error)
	PublishJSON(ctx context.Context, topic string, data []byte) error
	Publish(ctx context.Context, topic string, data []byte, attrs map[string]string) (string, error)
}

var _ Publisher = (*localqueue.Queue)(nil)

// NewPublisherFromEnv opens the on-box queue at FITGLUE_DB (localqueue.DefaultPath).
// The queue is returned twice: as the Publisher, and so a consuming service can Run it.
func NewPublisherFromEnv(ctx context.Context, logger infra.Logger) (pub Publisher, queue *localqueue.Queue, closeFn func(), err error) {
	path := localqueue.DefaultPath()
	q, err := localqueue.Open(path, logger)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("open queue %s: %w", path, err)
	}
	logger.Info(ctx, "Publishing to the on-box queue", "db", path)
	return q, q, func() { _ = q.Close() }, nil
}
