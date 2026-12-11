package apitransport

import (
	"crypto/tls"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// Dial connects to the gateway at address over TLS, which the gateway
// terminates, and retries unavailable calls with capped backoff.
func Dial(address string) (*grpc.ClientConn, error) {
	const retry = `{
		"methodConfig": [{
			"name": [{}],
			"retryPolicy": {
				"maxAttempts": 4,
				"initialBackoff": "0.5s",
				"maxBackoff": "4s",
				"backoffMultiplier": 2,
				"retryableStatusCodes": ["UNAVAILABLE"]
			}
		}]
	}`
	return grpc.NewClient(address,
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})),
		grpc.WithDefaultServiceConfig(retry),
	)
}
