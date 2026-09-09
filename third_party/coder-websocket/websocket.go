// Package websocket provides the coder/websocket API surface used by MCPC.
//
// The local adapter keeps development and air-gapped builds reproducible while
// retaining the compatible nhooyr transport implementation. Deployments can
// remove this replace directive and use the upstream coder/websocket module.
package websocket

import (
	"context"
	"net"
	"net/http"

	nhooyr "nhooyr.io/websocket"
)

type Conn = nhooyr.Conn
type AcceptOptions = nhooyr.AcceptOptions
type DialOptions = nhooyr.DialOptions
type MessageType = nhooyr.MessageType
type StatusCode = nhooyr.StatusCode

const (
	MessageText           = nhooyr.MessageText
	MessageBinary         = nhooyr.MessageBinary
	StatusNormalClosure   = nhooyr.StatusNormalClosure
	StatusPolicyViolation = nhooyr.StatusPolicyViolation
)

func Accept(w http.ResponseWriter, r *http.Request, opts *AcceptOptions) (*Conn, error) {
	return nhooyr.Accept(w, r, opts)
}

func Dial(ctx context.Context, urlStr string, opts *DialOptions) (*Conn, *http.Response, error) {
	return nhooyr.Dial(ctx, urlStr, opts)
}

func NetConn(ctx context.Context, c *Conn, msgType MessageType) net.Conn {
	return nhooyr.NetConn(ctx, c, msgType)
}
