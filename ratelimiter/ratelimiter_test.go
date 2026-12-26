package ratelimiter

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/ssh"
	"charm.land/wish/v2/testsession"
	"golang.org/x/sync/errgroup"
	"golang.org/x/time/rate"
)

func TestRateLimiterNoLimit(t *testing.T) {
	s := &ssh.Server{
		Handler: Middleware(NewRateLimiter(rate.Limit(0), 0, 5))(func(s ssh.Session) {
			s.Write([]byte("hello"))
		}),
	}

	sess := testsession.New(t, s, nil)
	if err := sess.Run(""); err == nil {
		t.Fatal("expected an error, got nil")
	}
}

func TestRateLimiterZeroedMaxEntried(t *testing.T) {
	s := &ssh.Server{
		Handler: Middleware(NewRateLimiter(rate.Limit(1), 1, 0))(func(s ssh.Session) {
			s.Write([]byte("hello"))
		}),
	}

	sess := testsession.New(t, s, nil)
	if err := sess.Run(""); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
}

func TestRateLimiter(t *testing.T) {
	s := &ssh.Server{
		Handler: Middleware(NewRateLimiter(rate.Limit(10), 4, 1))(func(s ssh.Session) {
			// noop
		}),
	}

	addr := testsession.Listen(t, s)

	g := errgroup.Group{}
	for i := 0; i < 10; i++ {
		g.Go(func() error {
			sess, err := testsession.NewClientSession(t, addr, nil)
			if err != nil {
				t.Fatalf("expected no errors, got %v", err)
			}
			if err := sess.Run(""); err != nil {
				return err
			}
			return nil
		})
	}

	if err := g.Wait(); err == nil {
		t.Fatal("expected error, got nil")
	}

	// after some time, it should reset and pass again
	time.Sleep(100 * time.Millisecond)
	sess, err := testsession.NewClientSession(t, addr, nil)
	if err != nil {
		t.Fatalf("expected no errors, got %v", err)
	}
	if err := sess.Run(""); err != nil {
		t.Fatalf("expected no errors, got %v", err)
	}
}

type stubAddr string

func (a stubAddr) Network() string { return "custom" }
func (a stubAddr) String() string  { return string(a) }

type stubSession struct {
	ssh.Session
	addr net.Addr
}

func (s stubSession) RemoteAddr() net.Addr { return s.addr }

func TestRateLimiterConcurrentFirstBurst(t *testing.T) {
	rl := NewRateLimiter(rate.Limit(1), 1, 16)
	sess := stubSession{addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 2222}}

	const workers = 32
	start := make(chan struct{})
	var wg sync.WaitGroup
	var allowed, rejected atomic.Int64

	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := rl.Allow(sess)
			switch {
			case err == nil:
				allowed.Add(1)
			case errors.Is(err, ErrRateLimitExceeded):
				rejected.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}

	close(start)
	wg.Wait()

	if allowed.Load() != 1 || rejected.Load() != workers-1 {
		t.Fatalf("got allowed=%d rejected=%d, want allowed=1 rejected=%d", allowed.Load(), rejected.Load(), workers-1)
	}
}

func TestRateLimiterRemoteAddr(t *testing.T) {
	rl := NewRateLimiter(rate.Limit(1), 1, 16)

	if err := rl.Allow(stubSession{addr: nil}); err != nil {
		t.Fatalf("nil RemoteAddr first call failed: %v", err)
	}
	if err := rl.Allow(stubSession{addr: stubAddr("192.0.2.1:10001")}); err != nil {
		t.Fatalf("custom addr first call failed: %v", err)
	}
	if err := rl.Allow(stubSession{addr: stubAddr("192.0.2.1:10002")}); !errors.Is(err, ErrRateLimitExceeded) {
		t.Fatalf("custom addr from same host got %v, want ErrRateLimitExceeded", err)
	}
}
