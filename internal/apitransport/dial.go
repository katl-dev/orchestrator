package apitransport

import (
	"crypto/tls"
	"net/url"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// Dial uses plaintext for a Unix socket and TLS for a network address.
// Both transports retry unavailable calls with capped backoff.
func Dial(address string) (*grpc.ClientConn, error) {
	path, err := unixSocketPath(address)
	if err != nil {
		return nil, err
	}
	creds := credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	if path != "" {
		// Pass the literal filesystem path through gRPC's URL parser.
		target := url.URL{Scheme: "unix", Path: path}
		address = target.String()
		creds = insecure.NewCredentials()
	}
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
		grpc.WithTransportCredentials(creds),
		grpc.WithDefaultServiceConfig(retry),
	)
}
