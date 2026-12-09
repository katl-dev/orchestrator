// Package cli implements seter's maintainer commands over the control plane API.
package cli

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"strings"
	"unicode"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

type Client struct {
	api            apiv1.APIClient
	stdout, stderr io.Writer
}

func Dial(address, _ string) (*grpc.ClientConn, error) {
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

func New(conn grpc.ClientConnInterface, token string, stdout, stderr io.Writer) *Client {
	return &Client{api: apiv1.NewAPIClient(unaryConn{conn, token}), stdout: stdout, stderr: stderr}
}

// unaryConn applies the CLI's credentials and deadline to every generated unary call.
type unaryConn struct {
	grpc.ClientConnInterface
	token string
}

func (c unaryConn) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	ctx, cancel := apitransport.CallContext(ctx, c.token, false)
	defer cancel()
	return c.ClientConnInterface.Invoke(ctx, method, args, reply, opts...)
}

func (c *Client) Run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		return c.usage("seter decide|approve|logs")
	}

	switch args[0] {
	case "decide", "approve":
		if len(args) > 3 {
			return c.usage("seter " + args[0] + " [id [choice]]")
		}
		if args[0] == "decide" {
			return c.decide(ctx, args[1:])
		}
		return c.approve(ctx, args[1:])
	case "logs":
		return c.logs(ctx, args[1:])
	default:
		return c.usage("seter decide|approve|logs")
	}
}

func (c *Client) usage(syntax string) int {
	_, _ = fmt.Fprintln(c.stderr, "Usage:", syntax)
	return 2
}

func (c *Client) callError(err error) int {
	s := status.Convert(err)
	_, _ = fmt.Fprintf(c.stderr, "seter: %s: %s\n", s.Code(), printable(s.Message()))
	return 1
}

func (c *Client) outputStatus(err error) int {
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "seter: write output: %s\n", printable(err.Error()))
		return 1
	}
	return 0
}

func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return '\uFFFD'
		}
		return r
	}, s)
}
