package lib

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"time"
)

// hostnameLookupTimeout bounds how long a name no DNS server answers for can
// hold the start.
const hostnameLookupTimeout = 5 * time.Second

// ResolveAdvertiseAddr turns CLUSTER_ADVERTISE_ADDR into the address this node
// advertises to the rest of the cluster.
//
// Left empty, memberlist picks the address itself, as upstream always let it.
// Inside a container that guess can be an address the other nodes cannot
// reach, and two forks worked around it in two ways, both kept here:
//
//   - "auto" takes the IPv4 the machine's own host name resolves to, and the
//     first non-loopback IPv4 when that gives none. Docker writes a
//     container's host name with its address on the container's network, while
//     the order of its interfaces changes from one start to the next: on
//     Swarm the first can be docker_gwbridge, which no other node reaches.
//   - an IP address or a host name is used as given, a name being resolved
//     first, as PluralKit's fork does.
func ResolveAdvertiseAddr(value string) (string, error) {
	switch value {
	case "":
		return "", nil
	case "auto":
		return autoAdvertiseAddr()
	}
	if ip := net.ParseIP(value); ip != nil {
		return ip.String(), nil
	}
	addrs, err := net.LookupHost(value)
	if err != nil {
		return "", fmt.Errorf("CLUSTER_ADVERTISE_ADDR %q: %w", value, err)
	}
	if len(addrs) == 0 {
		return "", fmt.Errorf("CLUSTER_ADVERTISE_ADDR %q resolves to no address", value)
	}
	return addrs[0], nil
}

func autoAdvertiseAddr() (string, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "", err
	}
	var resolved []string
	if name, err := os.Hostname(); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), hostnameLookupTimeout)
		defer cancel()
		// A name that does not resolve is common outside containers.
		resolved, _ = net.DefaultResolver.LookupHost(ctx, name)
	}
	return pickAdvertiseAddr(resolved, addrs)
}

// pickAdvertiseAddr takes the first of the resolved addresses that is a
// non-loopback IPv4 of this machine, else the machine's first one. Many hosts
// resolve their own name to 127.0.1.1, or to an address they do not hold.
func pickAdvertiseAddr(resolved []string, addrs []net.Addr) (string, error) {
	var own []string
	for _, addr := range addrs {
		if ipnet, ok := addr.(*net.IPNet); ok && !ipnet.IP.IsLoopback() && ipnet.IP.To4() != nil {
			own = append(own, ipnet.IP.String())
		}
	}
	for _, ip := range resolved {
		if slices.Contains(own, ip) {
			return ip, nil
		}
	}
	if len(own) == 0 {
		return "", errors.New("CLUSTER_ADVERTISE_ADDR=auto found no non-loopback IPv4 address")
	}
	return own[0], nil
}
