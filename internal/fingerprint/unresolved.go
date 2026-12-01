package fingerprint

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"time"
)

const (
	// UnresolvedPrefix marks a non-loopback host whose resolution failed with
	// EAI_NONAME (or EAI_NODATA). The host is the path; the hash is stable.
	UnresolvedPrefix = "unresolved:"
	// UnresolvedHash is the digest stored for every unresolved host.
	UnresolvedHash = "unresolved"
	// UnresolvedProbeTimeout is the longest a replay lookup waits. A timeout
	// or any error other than not-found invalidates the hit.
	UnresolvedProbeTimeout = time.Second
)

// ErrHostResolves is returned when a stored unresolved host now resolves.
var ErrHostResolves = errors.New("host now resolves")

// UnresolvedHost is one name stored as a negative input.
type UnresolvedHost struct {
	Host string
}

func (h UnresolvedHost) String() string { return h.Host }

// UnresolvedPath is the dep path stored next to repo files: unresolved:<host>.
func UnresolvedPath(host string) string {
	return UnresolvedPrefix + host
}

// ParseUnresolvedHost reports whether path is an unresolved:<host> input.
func ParseUnresolvedHost(path string) (UnresolvedHost, bool) {
	host, ok := strings.CutPrefix(path, UnresolvedPrefix)
	if !ok || host == "" || strings.ContainsAny(host, " /\t") {
		return UnresolvedHost{}, false
	}
	return UnresolvedHost{Host: host}, true
}

// HashUnresolvedHost is the stable digest of one unresolved-host input.
func HashUnresolvedHost(path string) string {
	return UnresolvedHash
}

// HostResolver looks up a host once per process. Concurrent callers of the
// same host share one lookup.
type HostResolver struct {
	timeout time.Duration
	lookup  func(ctx context.Context, host string) ([]string, error)

	mu    sync.Mutex
	calls map[string]*hostCall
}

type hostCall struct {
	done chan struct{}
	err  error
}

// SetLookup replaces the lookup. Tests use it to stub a host that resolves
// or times out without touching the network.
func (r *HostResolver) SetLookup(fn func(ctx context.Context, host string) ([]string, error)) {
	if r == nil {
		return
	}
	r.lookup = fn
}

// NewHostResolver returns a resolver that uses net.DefaultResolver.
func NewHostResolver() *HostResolver {
	return &HostResolver{
		timeout: UnresolvedProbeTimeout,
		lookup: func(ctx context.Context, host string) ([]string, error) {
			return net.DefaultResolver.LookupHost(ctx, host)
		},
		calls: make(map[string]*hostCall),
	}
}

// Resolve reports whether host is still unresolved. IsNotFound is nil.
// A successful lookup, a timeout, or any other error is non-nil: the hit
// that depended on this name failing must not be replayed.
func (r *HostResolver) Resolve(host UnresolvedHost) error {
	if r == nil {
		r = NewHostResolver()
	}
	key := host.Host
	r.mu.Lock()
	call, ok := r.calls[key]
	if !ok {
		call = &hostCall{done: make(chan struct{})}
		r.calls[key] = call
		r.mu.Unlock()
		call.err = r.lookupOnce(key)
		close(call.done)
		return call.err
	}
	r.mu.Unlock()
	<-call.done
	return call.err
}

func (r *HostResolver) lookupOnce(host string) error {
	timeout := r.timeout
	if timeout <= 0 {
		timeout = UnresolvedProbeTimeout
	}
	lookup := r.lookup
	if lookup == nil {
		lookup = func(ctx context.Context, host string) ([]string, error) {
			return net.DefaultResolver.LookupHost(ctx, host)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	addrs, err := lookup(ctx, host)
	if err == nil {
		if len(addrs) == 0 {
			return ErrHostResolves
		}
		return ErrHostResolves
	}
	var dns *net.DNSError
	if errors.As(err, &dns) && dns.IsNotFound {
		return nil
	}
	return err
}

// ProbeUnresolvedHosts looks up every unresolved: dep in parallel. The first
// failure (resolved, timeout, or any error other than not-found) is returned.
func ProbeUnresolvedHosts(resolver *HostResolver, paths []string) error {
	var hosts []UnresolvedHost
	seen := map[string]struct{}{}
	for _, path := range paths {
		host, ok := ParseUnresolvedHost(path)
		if !ok {
			continue
		}
		if _, dup := seen[host.Host]; dup {
			continue
		}
		seen[host.Host] = struct{}{}
		hosts = append(hosts, host)
	}
	if len(hosts) == 0 {
		return nil
	}
	if resolver == nil {
		resolver = NewHostResolver()
	}
	errCh := make(chan error, len(hosts))
	var wg sync.WaitGroup
	for _, host := range hosts {
		wg.Add(1)
		go func(host UnresolvedHost) {
			defer wg.Done()
			if err := resolver.Resolve(host); err != nil {
				errCh <- err
			}
		}(host)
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
