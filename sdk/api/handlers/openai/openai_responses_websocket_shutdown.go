package openai

import (
	"context"
	"errors"
)

// ErrResponsesWebsocketShutdown identifies a socket interrupted when its server's
// shutdown grace period expires.
var ErrResponsesWebsocketShutdown = errors.New("responses websocket: shutdown drain interrupted")

type responsesWebsocketShutdownKey struct{}

// WithResponsesWebsocketShutdown attaches the server's shutdown lifecycle before
// running the HTTP handler and its request log finalizers.
func WithResponsesWebsocketShutdown(ctx context.Context, draining <-chan struct{}) context.Context {
	return context.WithValue(ctx, responsesWebsocketShutdownKey{}, draining)
}

func responsesWebsocketDraining(ctx context.Context) <-chan struct{} {
	draining, _ := ctx.Value(responsesWebsocketShutdownKey{}).(<-chan struct{})
	return draining
}

func responsesWebsocketIsDraining(ctx context.Context) bool {
	select {
	case <-responsesWebsocketDraining(ctx):
		return true
	default:
		return false
	}
}
