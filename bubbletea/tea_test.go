package bubbletea

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/ssh"
	"charm.land/wish/v2/testsession"
	gossh "golang.org/x/crypto/ssh"
)

type sizeRecorder struct {
	mu       sync.Mutex
	sizes    []tea.WindowSizeMsg
	initial  chan struct{}
	initOnce sync.Once
	zeroSize chan struct{}
	zeroOnce sync.Once
	resized  chan tea.WindowSizeMsg
}

func newSizeRecorder() *sizeRecorder {
	return &sizeRecorder{
		initial:  make(chan struct{}),
		zeroSize: make(chan struct{}),
		resized:  make(chan tea.WindowSizeMsg, 16),
	}
}

func (r *sizeRecorder) record(msg tea.WindowSizeMsg) {
	r.mu.Lock()
	r.sizes = append(r.sizes, msg)
	r.mu.Unlock()

	if msg.Width == 0 && msg.Height == 0 {
		r.zeroOnce.Do(func() { close(r.zeroSize) })
		return
	}
	r.initOnce.Do(func() { close(r.initial) })
	select {
	case r.resized <- msg:
	default:
	}
}

func (r *sizeRecorder) snapshot() []tea.WindowSizeMsg {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]tea.WindowSizeMsg, len(r.sizes))
	copy(out, r.sizes)
	return out
}

type resizeModel struct {
	rec     *sizeRecorder
	panicOn bool
}

func (m resizeModel) Init() tea.Cmd {
	if m.panicOn {
		panic("boom")
	}
	return nil
}

func (m resizeModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if ws, ok := msg.(tea.WindowSizeMsg); ok {
		m.rec.record(ws)
	}
	return m, nil
}

func (m resizeModel) View() tea.View {
	return tea.NewView("")
}

type fakeContext struct {
	ssh.Context
	base context.Context
}

func (c *fakeContext) Deadline() (time.Time, bool) { return c.base.Deadline() }
func (c *fakeContext) Done() <-chan struct{}       { return c.base.Done() }
func (c *fakeContext) Err() error                  { return c.base.Err() }
func (c *fakeContext) Value(key any) any           { return c.base.Value(key) }

type fakeSession struct {
	ssh.Session
	ctx      ssh.Context
	pty      ssh.Pty
	winch    <-chan ssh.Window
	hasPty   bool
	emulated bool
}

func (s *fakeSession) Context() ssh.Context { return s.ctx }
func (s *fakeSession) Environ() []string    { return nil }
func (s *fakeSession) EmulatedPty() bool    { return s.emulated }
func (s *fakeSession) Pty() (ssh.Pty, <-chan ssh.Window, bool) {
	return s.pty, s.winch, s.hasPty
}

func (s *fakeSession) Read(_ []byte) (int, error) {
	<-s.ctx.Done()
	return 0, io.EOF
}

func (s *fakeSession) Write(p []byte) (int, error) { return len(p), nil }
func (s *fakeSession) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1234}
}

func TestMiddlewareClosedWindowChanges(t *testing.T) {
	sessCtx, sessCancel := context.WithCancel(t.Context())
	defer sessCancel()

	winch := make(chan ssh.Window, 1)
	winch <- ssh.Window{Width: 80, Height: 24}

	sess := &fakeSession{
		ctx:      &fakeContext{base: sessCtx},
		pty:      ssh.Pty{Term: "xterm", Window: ssh.Window{Width: 80, Height: 24}},
		winch:    winch,
		hasPty:   true,
		emulated: true,
	}

	rec := newSizeRecorder()
	nextCalled := make(chan struct{})

	handler := MiddlewareWithProgramHandler(func(_ ssh.Session) *tea.Program {
		return tea.NewProgram(
			resizeModel{rec: rec},
			tea.WithoutRenderer(),
			tea.WithInput(nil),
			tea.WithOutput(io.Discard),
			tea.WithWindowSize(80, 24),
		)
	})(func(_ ssh.Session) {
		close(nextCalled)
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		handler(sess)
	}()

	select {
	case <-rec.initial:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial window size")
	}

	// Closing the resize channel while the session context stays open must not
	// spin or emit zero-value WindowSizeMsg events.
	close(winch)

	select {
	case <-rec.zeroSize:
		t.Fatalf("received bogus zero WindowSizeMsg after windowChanges closed: %+v", rec.snapshot())
	case <-time.After(50 * time.Millisecond):
	}

	// Context cancellation must still quit the program cleanly even after
	// windowChanges has closed.
	sessCancel()

	select {
	case <-nextCalled:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for next handler after session context cancellation")
	}

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for middleware handler to return")
	}
}

func TestMiddlewareClosedWindowChangesEndToEnd(t *testing.T) {
	rec := newSizeRecorder()
	handlerDone := make(chan struct{})

	srv := &ssh.Server{
		Handler: MiddlewareWithProgramHandler(func(_ ssh.Session) *tea.Program {
			return tea.NewProgram(
				resizeModel{rec: rec},
				tea.WithoutRenderer(),
				tea.WithInput(nil),
				tea.WithOutput(io.Discard),
				tea.WithWindowSize(80, 24),
			)
		})(func(_ ssh.Session) {
			close(handlerDone)
		}),
	}

	addr := testsession.Listen(t, srv)
	client, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
		User:            "testuser",
		HostKeyCallback: gossh.InsecureIgnoreHostKey(), //nolint:gosec
	})
	if err != nil {
		t.Fatalf("dial ssh: %v", err)
	}
	defer func() { _ = client.Close() }()

	sess, err := client.NewSession()
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	if err := sess.RequestPty("xterm", 24, 80, nil); err != nil {
		t.Fatalf("request pty: %v", err)
	}
	if err := sess.Shell(); err != nil {
		t.Fatalf("start shell: %v", err)
	}

	select {
	case <-rec.initial:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial window size")
	}

	// Closing the session channel without closing the SSH client closes the
	// server's session request stream (and therefore sess.winch) while keeping
	// the connection-level sess.Context() alive.
	if err := sess.Close(); err != nil {
		t.Fatalf("close session: %v", err)
	}

	select {
	case <-rec.zeroSize:
		t.Fatalf("received bogus zero WindowSizeMsg after session channel closed: %+v", rec.snapshot())
	case <-time.After(100 * time.Millisecond):
	}

	// Closing the client cancels sess.Context(), which must terminate the program.
	_ = client.Close()

	select {
	case <-handlerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for session handler to exit")
	}
}

func TestMiddlewareWindowResizeAndCleanup(t *testing.T) {
	sessCtx, sessCancel := context.WithCancel(t.Context())
	defer sessCancel()

	winch := make(chan ssh.Window)
	sess := &fakeSession{
		ctx:      &fakeContext{base: sessCtx},
		pty:      ssh.Pty{Term: "xterm", Window: ssh.Window{Width: 80, Height: 24}},
		winch:    winch,
		hasPty:   true,
		emulated: true,
	}

	rec := newSizeRecorder()
	var prog *tea.Program
	progReady := make(chan struct{})
	nextCalled := make(chan struct{})

	handler := MiddlewareWithProgramHandler(func(_ ssh.Session) *tea.Program {
		prog = tea.NewProgram(
			resizeModel{rec: rec},
			tea.WithoutRenderer(),
			tea.WithInput(nil),
			tea.WithOutput(io.Discard),
		)
		close(progReady)
		return prog
	})(func(_ ssh.Session) {
		// The resize watcher must have stopped before next runs.
		select {
		case winch <- ssh.Window{Width: 10, Height: 10}:
			t.Error("resize watcher still receiving after program exited")
		case <-time.After(25 * time.Millisecond):
		}
		close(nextCalled)
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		handler(sess)
	}()

	<-progReady
	winch <- ssh.Window{Width: 120, Height: 40}

	select {
	case got := <-rec.resized:
		if got.Width != 120 || got.Height != 40 {
			t.Fatalf("got window size %dx%d, want 120x40", got.Width, got.Height)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for resize event")
	}

	prog.Quit()

	select {
	case <-nextCalled:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for next handler")
	}

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for handler to return")
	}
}

func TestMiddlewareResizeWatcherStopsOnPanic(t *testing.T) {
	sessCtx, sessCancel := context.WithCancel(t.Context())
	defer sessCancel()

	winch := make(chan ssh.Window)
	sess := &fakeSession{
		ctx:      &fakeContext{base: sessCtx},
		pty:      ssh.Pty{Term: "xterm", Window: ssh.Window{Width: 80, Height: 24}},
		winch:    winch,
		hasPty:   true,
		emulated: true,
	}

	rec := newSizeRecorder()
	handler := MiddlewareWithProgramHandler(func(_ ssh.Session) *tea.Program {
		return tea.NewProgram(
			resizeModel{rec: rec, panicOn: true},
			tea.WithoutRenderer(),
			tea.WithoutCatchPanics(),
			tea.WithInput(nil),
			tea.WithOutput(io.Discard),
		)
	})(func(_ ssh.Session) {
		t.Error("next handler should not run after panic")
	})

	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		handler(sess)
	}()

	if !panicked {
		t.Fatal("expected program panic to propagate")
	}

	// After panic unwind, the resize watcher goroutine must have exited rather
	// than leaking until sessCtx is canceled.
	select {
	case winch <- ssh.Window{Width: 100, Height: 30}:
		t.Fatal("resize watcher goroutine leaked after program panic")
	case <-time.After(50 * time.Millisecond):
	}
}
