package fingerprint

import (
	"errors"
	"fmt"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// ClosedPortPrefix marks a loopback address every probe refused.
	ClosedPortPrefix = "closed:"
	// ClosedPortHash is the digest stored for every closed port. The address
	// itself is the path, so the hash only has to be stable.
	ClosedPortHash = "closed"
	// ClosedPortProbeTimeout is the longest a replay probe waits. A connect
	// that does not finish inside it invalidates the hit.
	ClosedPortProbeTimeout = 50 * time.Millisecond
)

// ErrClosedPortOpen is returned when a stored closed port accepts a connection.
var ErrClosedPortOpen = errors.New("closed port is open")

// ClosedPort is one loopback address stored as a negative input.
type ClosedPort struct {
	Host string
	Port int
}

func (p ClosedPort) String() string {
	return net.JoinHostPort(p.Host, strconv.Itoa(p.Port))
}

// ClosedPortPath is the dep path stored next to repo files: closed:<host>:<port>.
func ClosedPortPath(host string, port int) string {
	return ClosedPortPrefix + net.JoinHostPort(host, strconv.Itoa(port))
}

// ParseClosedPort reports whether path is a closed:<host>:<port> input.
// host is the exact loopback or unspecified local address the test connected to.
// 127.0.0.2 is not 127.0.0.1. ::1 stays ::1. 0.0.0.0 and :: stay canonicalized.
// Anything else is not a port.
func ParseClosedPort(path string) (ClosedPort, bool) {
	rest, ok := strings.CutPrefix(path, ClosedPortPrefix)
	if !ok || rest == "" {
		return ClosedPort{}, false
	}
	host, portStr, err := net.SplitHostPort(rest)
	if err != nil {
		return ClosedPort{}, false
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return ClosedPort{}, false
	}
	ip := net.ParseIP(host)
	if ip == nil || (!ip.IsLoopback() && !ip.IsUnspecified()) {
		return ClosedPort{}, false
	}
	if ip4 := ip.To4(); ip4 != nil {
		return ClosedPort{Host: ip4.String(), Port: port}, true
	}
	return ClosedPort{Host: ip.String(), Port: port}, true
}

// HashClosedPort is the stable digest of one closed-port input. The address
// joins fullKey through the dep path, so every closed port shares this hash.
func HashClosedPort(path string) string {
	return ClosedPortHash
}

// ClosedPortProber probes loopback addresses once per process. Concurrent
// callers of the same address share one dial.
type ClosedPortProber struct {
	timeout time.Duration
	dial    func(network, address string, timeout time.Duration) (net.Conn, error)

	mu    sync.Mutex
	calls map[string]*closedPortCall
}

type closedPortCall struct {
	done chan struct{}
	err  error
}

// NewClosedPortProber returns a prober that dials with DialTimeout.
func NewClosedPortProber() *ClosedPortProber {
	return &ClosedPortProber{
		timeout: ClosedPortProbeTimeout,
		dial: func(network, address string, timeout time.Duration) (net.Conn, error) {
			return net.DialTimeout(network, address, timeout)
		},
		calls: make(map[string]*closedPortCall),
	}
}

// Probe reports whether addr is still closed. A refused connect is nil.
// A successful connect, a timeout, or any other error is non-nil: the hit
// that depended on this port being closed must not be replayed.
func (p *ClosedPortProber) Probe(addr ClosedPort) error {
	if p == nil {
		p = NewClosedPortProber()
	}
	if ip := net.ParseIP(addr.Host); ip != nil && ip.IsUnspecified() && runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return fmt.Errorf("closed unspecified port %s unsupported on %s", addr.String(), runtime.GOOS)
	}
	key := addr.String()
	network := "tcp"
	if strings.Contains(addr.Host, ":") {
		network = "tcp6"
	}

	p.mu.Lock()
	call, ok := p.calls[key]
	if !ok {
		call = &closedPortCall{done: make(chan struct{})}
		p.calls[key] = call
		p.mu.Unlock()
		call.err = p.dialOnce(network, key)
		close(call.done)
		return call.err
	}
	p.mu.Unlock()
	<-call.done
	return call.err
}

func (p *ClosedPortProber) dialOnce(network, address string) error {
	timeout := p.timeout
	if timeout <= 0 {
		timeout = ClosedPortProbeTimeout
	}
	dial := p.dial
	if dial == nil {
		dial = func(network, address string, timeout time.Duration) (net.Conn, error) {
			return net.DialTimeout(network, address, timeout)
		}
	}
	conn, err := dial(network, address, timeout)
	if err == nil {
		_ = conn.Close()
		return ErrClosedPortOpen
	}
	if isConnectionRefused(err) {
		return nil
	}
	return err
}

func isConnectionRefused(err error) bool {
	var op *net.OpError
	if errors.As(err, &op) {
		err = op.Err
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection refused") || strings.Contains(msg, "connect: refused")
}

// ProbeClosedPorts probes every closed: dep in parallel. The first failure
// (open, timeout, or any error other than refused) is returned. Non-port
// paths are ignored.
func ProbeClosedPorts(prober *ClosedPortProber, paths []string) error {
	var addrs []ClosedPort
	seen := map[string]struct{}{}
	for _, path := range paths {
		addr, ok := ParseClosedPort(path)
		if !ok {
			continue
		}
		if _, dup := seen[addr.String()]; dup {
			continue
		}
		seen[addr.String()] = struct{}{}
		addrs = append(addrs, addr)
	}
	if len(addrs) == 0 {
		return nil
	}
	if prober == nil {
		prober = NewClosedPortProber()
	}
	errCh := make(chan error, len(addrs))
	var wg sync.WaitGroup
	for _, addr := range addrs {
		wg.Add(1)
		go func(addr ClosedPort) {
			defer wg.Done()
			if err := prober.Probe(addr); err != nil {
				errCh <- err
			}
		}(addr)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			return err
		}
	}
	return nil
}
