// SPDX-License-Identifier: GPL-3.0-or-later

package connlimit

import (
	"net"
	"sync"
	"testing"
)

func tcp(ip string) net.Addr { return &net.TCPAddr{IP: net.ParseIP(ip), Port: 40000} }

func TestLimiterCapsPerClient(t *testing.T) {
	l := &Limiter{Max: 2}
	r1, ok := l.Acquire(tcp("203.0.113.7"))
	if !ok {
		t.Fatal("first connection refused")
	}
	if _, ok := l.Acquire(tcp("203.0.113.7")); !ok {
		t.Fatal("second connection refused")
	}
	if _, ok := l.Acquire(tcp("203.0.113.7")); ok {
		t.Fatal("third connection admitted over a cap of 2")
	}
	if _, ok := l.Acquire(tcp("203.0.113.8")); !ok {
		t.Fatal("another client was refused by the first client's cap")
	}
	r1()
	if _, ok := l.Acquire(tcp("203.0.113.7")); !ok {
		t.Fatal("slot not reusable after release")
	}
}

func TestLimiterForgetsIdleClients(t *testing.T) {
	l := &Limiter{Max: 4}
	release, _ := l.Acquire(tcp("203.0.113.7"))
	release()
	if len(l.counts) != 0 {
		t.Fatalf("idle client still tracked: %v", l.counts)
	}
}

func TestLimiterGroupsIPv6BySlash64(t *testing.T) {
	l := &Limiter{Max: 1}
	if _, ok := l.Acquire(tcp("2001:db8:1:2::1")); !ok {
		t.Fatal("first connection refused")
	}
	if _, ok := l.Acquire(tcp("2001:db8:1:2:ffff::9")); ok {
		t.Fatal("same /64 admitted over the cap")
	}
	if _, ok := l.Acquire(tcp("2001:db8:1:3::1")); !ok {
		t.Fatal("different /64 refused")
	}
}

func TestLimiterTreatsMappedIPv4AsIPv4(t *testing.T) {
	l := &Limiter{Max: 1}
	if _, ok := l.Acquire(tcp("::ffff:203.0.113.7")); !ok {
		t.Fatal("first connection refused")
	}
	if _, ok := l.Acquire(tcp("203.0.113.7")); ok {
		t.Fatal("mapped and plain IPv4 counted as different clients")
	}
}

func TestLimiterExemptsLocalSources(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "::1", "172.17.0.1", "10.0.0.5", "fe80::1", "fd00::1"} {
		l := &Limiter{Max: 1}
		l.Acquire(tcp(ip))
		if _, ok := l.Acquire(tcp(ip)); !ok {
			t.Errorf("%s: local source was capped", ip)
		}
		strict := &Limiter{Max: 1, CountLocal: true}
		strict.Acquire(tcp(ip))
		if _, ok := strict.Acquire(tcp(ip)); ok {
			t.Errorf("%s: CountLocal did not cap a local source", ip)
		}
	}
}

func TestLimiterDisabled(t *testing.T) {
	var none *Limiter
	for _, l := range []*Limiter{none, {}, {Max: -1}} {
		for i := 0; i < 1000; i++ {
			if _, ok := l.Acquire(tcp("203.0.113.7")); !ok {
				t.Fatal("disabled limiter refused a connection")
			}
		}
	}
}

func TestLimiterConcurrent(t *testing.T) {
	l := &Limiter{Max: 8}
	var wg sync.WaitGroup
	var mu sync.Mutex
	held, peak := 0, 0
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, ok := l.Acquire(tcp("203.0.113.7"))
			if !ok {
				return
			}
			mu.Lock()
			held++
			if held > peak {
				peak = held
			}
			mu.Unlock()
			mu.Lock()
			held--
			mu.Unlock()
			release()
		}()
	}
	wg.Wait()
	if peak > 8 {
		t.Fatalf("held %d connections over a cap of 8", peak)
	}
	if len(l.counts) != 0 {
		t.Fatalf("counts leaked: %v", l.counts)
	}
}
