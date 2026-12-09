//go:build runnerhost && linux

// sandboxprobe is built statically so its tests can give the sandbox only the
// shell's closure and the probe itself.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "probe:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	switch args[0] {
	case "env":
		return json.NewEncoder(os.Stdout).Encode(os.Environ())
	case "stat":
		for _, path := range args[1:] {
			_, err := os.Stat(path)
			switch {
			case err == nil:
				fmt.Printf("present %s\n", path)
			case os.IsNotExist(err):
				fmt.Printf("absent %s\n", path)
			default:
				return err
			}
		}
	case "dial":
		network, address := args[1], args[2]
		if network == "abstract" {
			network, address = "unix", "@"+address
		}
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return fmt.Errorf("dial: %w", err)
		}
		return conn.Close()
	case "resolve":
		resolver := net.Resolver{PreferGo: true}
		addresses, err := resolver.LookupNetIP(ctx, "ip", args[1])
		if err != nil {
			return fmt.Errorf("resolve: %w", err)
		}
		return json.NewEncoder(os.Stdout).Encode(addresses)
	case "network":
		addresses, err := net.InterfaceAddrs()
		if err != nil {
			return err
		}
		for _, address := range addresses {
			prefix, err := netip.ParsePrefix(address.String())
			if err != nil {
				return err
			}
			fmt.Println(prefix.Addr())
		}
		routes, err := os.ReadFile("/proc/net/route")
		if err != nil {
			return err
		}
		for line := range strings.SplitSeq(string(routes), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 4 && fields[1] == "00000000" {
				gw, err := strconv.ParseUint(fields[2], 16, 32)
				if err != nil {
					return err
				}
				fmt.Printf("gateway %s\n", netip.AddrFrom4([4]byte{byte(gw), byte(gw >> 8), byte(gw >> 16), byte(gw >> 24)}))
				break
			}
		}
	case "kvm":
		return kvm()
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
	return nil
}
