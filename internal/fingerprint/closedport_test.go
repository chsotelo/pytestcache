package fingerprint

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseClosedPort(t *testing.T) {
	okCases := []struct {
		in   string
		host string
		port int
	}{
		{"closed:127.0.0.1:6379", "127.0.0.1", 6379},
		{"closed:[::1]:6379", "::1", 6379},
		{"closed:127.0.0.2:6379", "127.0.0.2", 6379},
		{"closed:127.1.2.3:1", "127.1.2.3", 1},
		{"closed:127.0.0.1:0", "127.0.0.1", 0},
		{"closed:127.0.0.1:65535", "127.0.0.1", 65535},
		{"closed:0.0.0.0:8001", "0.0.0.0", 8001},
		{"closed:[::]:8001", "::", 8001},
		{"closed:[0:0:0:0:0:0:0:0]:8001", "::", 8001},
		{"closed:[::ffff:0.0.0.0]:8001", "0.0.0.0", 8001},
		{"closed:0.0.0.0:0", "0.0.0.0", 0},
		{"closed:0.0.0.0:65535", "0.0.0.0", 65535},
	}
	for _, tc := range okCases {
		got, ok := ParseClosedPort(tc.in)
		if !ok || got.Host != tc.host || got.Port != tc.port {
			t.Fatalf("ParseClosedPort(%q) = %+v ok=%v, want %s:%d", tc.in, got, ok, tc.host, tc.port)
		}
		if HashClosedPort(tc.in) != ClosedPortHash {
			t.Fatalf("hash of %q = %q, want %q", tc.in, HashClosedPort(tc.in), ClosedPortHash)
		}
	}
	bad := []string{
		"",
		"closed:",
		"closed:127.0.0.1",
		"closed:0.0.0.0",
		"closed:192.0.2.1:9",
		"closed:localhost:6379",
		"closed:127.0.0.1:99999",
		"closed:127.0.0.1:-1",
		"closed:0.0.0.0:-1",
		"reads:closed:127.0.0.1:1",
		"pkg/mod.py",
	}
	for _, in := range bad {
		if _, ok := ParseClosedPort(in); ok {
			t.Fatalf("ParseClosedPort(%q) accepted a non-port", in)
		}
	}
}

func TestClosedPortProberOneDialPerAddress(t *testing.T) {
	var dials atomic.Int32
	var started sync.WaitGroup
	started.Add(1)
	release := make(chan struct{})
	prober := &ClosedPortProber{
		timeout: 50 * time.Millisecond,
		dial: func(network, address string, timeout time.Duration) (net.Conn, error) {
			dials.Add(1)
			started.Done()
			<-release
			return nil, errors.New("connect: connection refused")
		},
		calls: make(map[string]*closedPortCall),
	}
	addr := ClosedPort{Host: "127.0.0.1", Port: 6379}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := prober.Probe(addr); err != nil {
				t.Errorf("refused probe: %v", err)
			}
		}()
	}
	started.Wait()
	close(release)
	wg.Wait()
	if got := dials.Load(); got != 1 {
		t.Fatalf("dials = %d, want 1", got)
	}

	// A second address is its own dial, and a repeat of the first is not.
	var other atomic.Int32
	prober.dial = func(network, address string, timeout time.Duration) (net.Conn, error) {
		other.Add(1)
		return nil, errors.New("connect: connection refused")
	}
	if err := prober.Probe(addr); err != nil {
		t.Fatal(err)
	}
	if err := prober.Probe(ClosedPort{Host: "::1", Port: 6379}); err != nil {
		t.Fatal(err)
	}
	if got := other.Load(); got != 1 {
		t.Fatalf("second address dials = %d, want 1 (first address stays memoized)", got)
	}
}

func TestProbeClosedPortsParallelAndConservative(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	openAddr := ln.Addr().String()

	prober := NewClosedPortProber()
	err = ProbeClosedPorts(prober, []string{
		"closed:" + openAddr,
		"pkg/mod.py",
		"closed:127.0.0.1:1",
	})
	if err == nil {
		t.Fatal("an open port must invalidate the probe set")
	}

	refused := NewClosedPortProber()
	if err := ProbeClosedPorts(refused, []string{"closed:127.0.0.1:1", "not-a-port"}); err != nil {
		t.Fatalf("refused port: %v", err)
	}

	// A timeout is not a refusal.
	slow := &ClosedPortProber{
		timeout: time.Millisecond,
		dial: func(network, address string, timeout time.Duration) (net.Conn, error) {
			return nil, &net.OpError{Op: "dial", Net: network, Err: timeoutError{}}
		},
		calls: make(map[string]*closedPortCall),
	}
	if err := slow.Probe(ClosedPort{Host: "127.0.0.1", Port: 9}); err == nil {
		t.Fatal("a non-refused error must invalidate")
	}
}

func TestClosedPortProberUnspecified(t *testing.T) {
	// Unspecified addresses (0.0.0.0 and ::) dial with the matching network and
	// follow the same refused=nil, open=ErrClosedPortOpen rule.
	var dialed []string
	var dialMu sync.Mutex
	unspec := &ClosedPortProber{
		timeout: time.Millisecond,
		dial: func(network, address string, timeout time.Duration) (net.Conn, error) {
			dialMu.Lock()
			dialed = append(dialed, network+" "+address)
			dialMu.Unlock()
			if address == "0.0.0.0:8001" {
				c1, c2 := net.Pipe()
				_ = c2.Close()
				return c1, nil
			}
			return nil, errors.New("connect: connection refused")
		},
		calls: make(map[string]*closedPortCall),
	}
	if err := unspec.Probe(ClosedPort{Host: "::", Port: 8006}); err != nil {
		t.Fatalf("refused [::] probe: %v", err)
	}
	if err := unspec.Probe(ClosedPort{Host: "0.0.0.0", Port: 8001}); !errors.Is(err, ErrClosedPortOpen) {
		t.Fatalf("open 0.0.0.0 probe = %v, want ErrClosedPortOpen", err)
	}
	if len(dialed) != 2 || dialed[0] != "tcp6 [::]:8006" || dialed[1] != "tcp 0.0.0.0:8001" {
		t.Fatalf("unexpected unspecified dials: %v", dialed)
	}
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }
