//go:build runnerhost && linux

// sandboxprobe is built statically so its tests can give the sandbox only the
// shell's closure and the probe itself.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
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
	case "caps":
		status, err := os.ReadFile("/proc/self/status")
		if err != nil {
			return err
		}
		for line := range strings.SplitSeq(string(status), "\n") {
			name, _, _ := strings.Cut(line, ":")
			switch name {
			case "CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb":
				fmt.Println(line)
			}
		}
	case "readonly":
		for _, path := range args[1:] {
			// Ask for a read-write remount first: a plain write fails on a
			// read-only bind even for a process that could remount it.
			if err := unix.Mount("", path, "", unix.MS_REMOUNT|unix.MS_BIND, ""); !errors.Is(err, unix.EPERM) {
				return fmt.Errorf("readonly %s: remount read-write returned %v, want EPERM", path, err)
			}
			// Use an exclusive create so a repeat cannot overwrite a canary.
			file, err := os.OpenFile(filepath.Join(path, "sandboxprobe-canary"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err == nil {
				_ = file.Close()
				return fmt.Errorf("readonly %s: create unexpectedly succeeded", path)
			}
			if !errors.Is(err, unix.EROFS) {
				return fmt.Errorf("readonly %s: create returned %w, want EROFS", path, err)
			}
			fmt.Printf("readonly %s\n", path)
		}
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
		return kvm("")
	case "kvm-serve":
		return kvm(args[1])
	case "kvm-step":
		conn, err := (&net.Dialer{}).DialContext(ctx, "unix", args[1])
		if err != nil {
			return err
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, err = io.Copy(os.Stdout, conn)
		return err
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
	return nil
}
