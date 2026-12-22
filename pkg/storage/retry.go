package storage

import (
	"context"
	"errors"
	"net/http"
	"time"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	log "github.com/rs/zerolog/log"
)

const (
	readAttempts        = 4
	readRetryBackoff    = 500 * time.Millisecond
	readMaxRetryBackoff = 5 * time.Second
)

var readRetryBudget = 2 * time.Minute

// retryRead tries to fetch a part of an image until the budget is spent. A
// reset connection or a throttled response is transient, but an error reaches
// every process that waits for the same bytes as an EIO, which in a fresh
// container is an ImportError. What the source refuses is only tried a few
// times.
func retryRead(ctx context.Context, source string, attempt func() error) error {
	started := time.Now()
	backoff := readRetryBackoff
	for i := 1; ; i++ {
		err := attempt()
		if err == nil || ctx.Err() != nil {
			return err
		}
		if i >= readAttempts && (refused(err) || time.Since(started) >= readRetryBudget) {
			return err
		}
		log.Warn().Err(err).Str("source", source).Int("attempt", i).Dur("retry_in", backoff).Msg("image read failed, retrying")
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return ctx.Err()
		}
		backoff = min(2*backoff, readMaxRetryBackoff)
	}
}

// refused reports whether the registry or the bucket answered that it will not
// serve the request.
func refused(err error) bool {
	status := 0
	var fromRegistry *transport.Error
	var fromBucket *awshttp.ResponseError
	switch {
	case errors.As(err, &fromRegistry):
		status = fromRegistry.StatusCode
	case errors.As(err, &fromBucket):
		status = fromBucket.HTTPStatusCode()
	}
	return status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests
}
