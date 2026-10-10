package terra

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The SDK detaches the connection context from HTTP cancellation so stateful
// sessions can outlive individual HTTP requests. Our sessions are stateless:
// restore each request's lifetime while retaining the SDK's method context,
// including explicit JSON-RPC cancellation and request metadata.
func mcpHTTPRequestContext(requestCtx context.Context) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			var cancel context.CancelFunc
			if deadline, ok := requestCtx.Deadline(); ok {
				ctx, cancel = context.WithDeadline(ctx, deadline)
			} else {
				ctx, cancel = context.WithCancel(ctx)
			}
			defer cancel()
			cancelRequest := func() {
				// WithDeadline already propagates deadline expiry. Calling
				// cancel here could race its timer and turn a timeout into
				// context.Canceled, losing the method's timeout classification.
				if requestCtx.Err() != context.DeadlineExceeded {
					cancel()
				}
			}
			stop := context.AfterFunc(requestCtx, cancelRequest)
			defer stop()
			// AfterFunc runs asynchronously. Do not start an already-canceled
			// request with a temporarily live context.
			if requestCtx.Err() != nil {
				cancelRequest()
			}
			return next(ctx, method, req)
		}
	}
}
