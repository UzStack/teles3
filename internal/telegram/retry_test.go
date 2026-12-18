package telegram

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tgerr"
)

type invokerFunc func(ctx context.Context, input bin.Encoder, output bin.Decoder) error

func (f invokerFunc) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	return f(ctx, input, output)
}

func TestRetryInternal(t *testing.T) {
	delays := []time.Duration{0, 0, 0}
	run := func(errs ...error) (int, error) {
		calls := 0
		next := invokerFunc(func(context.Context, bin.Encoder, bin.Decoder) error {
			calls++
			if calls <= len(errs) {
				return errs[calls-1]
			}
			return nil
		})
		err := retryInternal(delays).Handle(next)(context.Background(), nil, nil)
		return calls, err
	}
	interDC := tgerr.New(500, "INTERDC_CALL_ERROR")
	if calls, err := run(interDC, tgerr.New(500, "RPC_CALL_FAIL")); err != nil || calls != 3 {
		t.Fatalf("transient errors: calls=%d err=%v", calls, err)
	}
	if calls, err := run(tgerr.New(-503, "Timeout")); err != nil || calls != 2 {
		t.Fatalf("timeout: calls=%d err=%v", calls, err)
	}
	if calls, err := run(interDC, interDC, interDC, interDC); !errors.Is(err, interDC) || calls != 4 {
		t.Fatalf("gives up after the delays: calls=%d err=%v", calls, err)
	}
	if calls, err := run(tgerr.New(400, "FILE_PARTS_INVALID")); err == nil || calls != 1 {
		t.Fatalf("a bad request is not retried: calls=%d err=%v", calls, err)
	}
}
