package fingerprint

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

func TestParseUnresolvedHost(t *testing.T) {
	host, ok := ParseUnresolvedHost("unresolved:redis.invalid")
	if !ok || host.Host != "redis.invalid" {
		t.Fatalf("parse = %+v %v", host, ok)
	}
	if _, ok := ParseUnresolvedHost("unresolved:"); ok {
		t.Fatal("empty host must not parse")
	}
	if _, ok := ParseUnresolvedHost("closed:127.0.0.1:1"); ok {
		t.Fatal("a closed port is not an unresolved host")
	}
}

func TestHostResolverNotFoundStands(t *testing.T) {
	r := NewHostResolver()
	r.lookup = func(ctx context.Context, host string) ([]string, error) {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	if err := r.Resolve(UnresolvedHost{Host: "redis.invalid"}); err != nil {
		t.Fatalf("not-found must keep the hit, got %v", err)
	}
}

func TestHostResolverNowResolves(t *testing.T) {
	r := NewHostResolver()
	r.lookup = func(ctx context.Context, host string) ([]string, error) {
		return []string{"192.0.2.1"}, nil
	}
	err := r.Resolve(UnresolvedHost{Host: "redis.example"})
	if !errors.Is(err, ErrHostResolves) {
		t.Fatalf("resolved host must drop the hit, got %v", err)
	}
}

func TestHostResolverTimeoutDropsHit(t *testing.T) {
	r := NewHostResolver()
	r.timeout = 20 * time.Millisecond
	r.lookup = func(ctx context.Context, host string) ([]string, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	err := r.Resolve(UnresolvedHost{Host: "slow.example"})
	if err == nil || errors.Is(err, ErrHostResolves) {
		t.Fatalf("timeout must drop the hit without looking like a resolution, got %v", err)
	}
}

func TestProbeUnresolvedHostsParallel(t *testing.T) {
	r := NewHostResolver()
	r.lookup = func(ctx context.Context, host string) ([]string, error) {
		if host == "gone.invalid" {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		return []string{"192.0.2.9"}, nil
	}
	err := ProbeUnresolvedHosts(r, []string{"unresolved:gone.invalid", "unresolved:back.example", "closed:127.0.0.1:1"})
	if !errors.Is(err, ErrHostResolves) {
		t.Fatalf("a resolving host must fail the probe, got %v", err)
	}
}
