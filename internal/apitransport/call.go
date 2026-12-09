package apitransport

import (
	"context"
	"time"

	"google.golang.org/grpc/metadata"
)

// CallContext sets the unary deadline and bearer metadata. When
// replaceAuthorization is true, the configured credential replaces any
// inherited authorization while preserving other outgoing metadata.
func CallContext(ctx context.Context, token string, replaceAuthorization bool) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	const header = "authorization"
	switch {
	case replaceAuthorization:
		headers, _ := metadata.FromOutgoingContext(ctx)
		if headers == nil {
			headers = metadata.MD{}
		}
		headers.Set(header, "Bearer "+token)
		ctx = metadata.NewOutgoingContext(ctx, headers)
	case token != "":
		ctx = metadata.AppendToOutgoingContext(ctx, header, "Bearer "+token)
	}
	return ctx, cancel
}
