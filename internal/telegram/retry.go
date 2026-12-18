package telegram

import (
	"context"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// retryInternal retries requests Telegram failed on its own side
// (RPC_CALL_FAIL, INTERDC_CALL_ERROR, timeouts), as its docs advise. Without
// it one such reply to one 512 KiB piece fails a whole blob, and a client
// like mc then aborts a multi-gigabyte upload. A retried send keeps its
// random_id, so Telegram does not post the message twice.
func retryInternal(delays []time.Duration) telegram.Middleware {
	return telegram.MiddlewareFunc(func(next tg.Invoker) telegram.InvokeFunc {
		return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			for attempt := 0; ; attempt++ {
				err := next.Invoke(ctx, input, output)
				if err == nil || attempt >= len(delays) || !telegramSideError(err) {
					return err
				}
				select {
				case <-ctx.Done():
					return err
				case <-time.After(delays[attempt]):
				}
			}
		}
	})
}

// telegramSideError reports a server error (500 and up, or -503 Timeout):
// the request itself was fine.
func telegramSideError(err error) bool {
	rpcErr, ok := tgerr.As(err)
	return ok && (rpcErr.Code >= 500 || rpcErr.Code == -503)
}
