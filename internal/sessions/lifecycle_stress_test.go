package sessions

import (
	"context"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"nodeshell/internal/hosts"
	"nodeshell/internal/knownhosts"
	"nodeshell/internal/sshtest"
)

// Repeatable lifecycle soak coverage. Defaults stay small for CI; an explicit
// opt-in raises the number of rounds and concurrent sessions:
//
//	NODESHELL_SOAK_ROUNDS=50 NODESHELL_SOAK_SESSIONS=8 \
//	  go test -race -count=1 -timeout 5m -run TestManagerLifecycleStress ./internal/sessions
//
// Assertions are deterministic state/event/completion checks with bounded
// waits. There are no global goroutine or heap thresholds.
const (
	lifecycleStressDefaultRounds   = 2
	lifecycleStressDefaultSessions = 3

	lifecycleStressConnectTimeout = 10 * time.Second
	lifecycleStressWaitTimeout    = 5 * time.Second

	lifecycleStressChunkSize       = 4096
	lifecycleStressChunksPerStream = 12 // 48KiB per stream, 96KiB per session
)

var lifecycleStressMarker = regexp.MustCompile(`S[0-9]+:[OE][0-9]+:`)

func lifecycleStressEnvInt(t *testing.T, name string, fallback int) int {
	t.Helper()
	raw, ok := os.LookupEnv(name)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		t.Fatalf("%s must be a positive integer, got %q", name, raw)
	}
	return n
}

func lifecycleStressConfig(t *testing.T) (rounds, sessions int) {
	t.Helper()
	rounds = lifecycleStressEnvInt(t, "NODESHELL_SOAK_ROUNDS", lifecycleStressDefaultRounds)
	sessions = lifecycleStressEnvInt(t, "NODESHELL_SOAK_SESSIONS", lifecycleStressDefaultSessions)
	return rounds, sessions
}

// lifecycleStressJoinedData concatenates session:data for one session only.
func lifecycleStressJoinedData(s *recordSink, sessionID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var sb strings.Builder
	for _, e := range s.events {
		if e.name != EventSessionData {
			continue
		}
		if d, ok := e.payload.(DataEvent); ok && d.SessionID == sessionID {
			sb.WriteString(d.Data)
		}
	}
	return sb.String()
}

type lifecycleStressTimeline struct {
	dataCount   int
	closedCount int
	errorCount  int
	lastData    int
	closed      int
}

// lifecycleStressSessionTimeline records event ordering for one session.
func lifecycleStressSessionTimeline(s *recordSink, sessionID string) lifecycleStressTimeline {
	s.mu.Lock()
	defer s.mu.Unlock()
	tl := lifecycleStressTimeline{lastData: -1, closed: -1}
	for i, e := range s.events {
		switch e.name {
		case EventSessionData:
			if d, ok := e.payload.(DataEvent); ok && d.SessionID == sessionID {
				tl.dataCount++
				tl.lastData = i
			}
		case EventSessionClosed:
			if c, ok := e.payload.(ClosedEvent); ok && c.SessionID == sessionID {
				tl.closedCount++
				if tl.closed < 0 {
					tl.closed = i
				}
			}
		case EventSessionError:
			if er, ok := e.payload.(ErrorEvent); ok && er.SessionID == sessionID {
				tl.errorCount++
			}
		}
	}
	return tl
}

func lifecycleStressManagerSizes(m *Manager) (sessions, inflight int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions), len(m.inflight)
}

func lifecycleStressConnect(t *testing.T, m *Manager, hostID string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), lifecycleStressConnectTimeout)
	defer cancel()
	res, err := m.Connect(ctx, hostID, ConnectOptions{Password: "secret"})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if res.SessionID == "" {
		t.Fatal("Connect returned an empty session id")
	}
	return res.SessionID
}

func lifecycleStressDisconnectAll(t *testing.T, m *Manager, ids []string) {
	t.Helper()
	errs := make(chan error, len(ids))
	for _, id := range ids {
		id := id
		go func() { errs <- m.Disconnect(id) }()
	}
	for range ids {
		select {
		case err := <-errs:
			if err != nil {
				t.Fatalf("Disconnect: %v", err)
			}
		case <-time.After(lifecycleStressWaitTimeout):
			t.Fatal("timed out waiting for Disconnect")
		}
	}
}

// TestManagerLifecycleStressConnectCloseRounds reuses one real manager over
// repeated real-server connect/echo/disconnect rounds. Every round must leave
// no sessions or in-flight connects, close each batcher after its output, and
// release server-side session channels.
func TestManagerLifecycleStressConnectCloseRounds(t *testing.T) {
	rounds, perRound := lifecycleStressConfig(t)
	srv := sshtest.New(t)
	srv.SetPasswordOK(func(user, pass string) bool { return true })
	sink := &recordSink{}
	m, h, k := newTestManager(t, t.TempDir(), sink)
	t.Cleanup(m.DisposeAll)
	t.Cleanup(srv.CloseConnections)
	hostID := addHost(t, h, "lab", srv.Addr, "user")
	host, port := splitHostPort(t, srv.Addr)
	if err := k.Remember(host, port, srv.HostKeyFingerprint()); err != nil {
		t.Fatalf("Remember: %v", err)
	}

	closedTotal := 0
	for round := 0; round < rounds; round++ {
		ids := make([]string, 0, perRound)
		sessions := make(map[string]*Session, perRound)
		markers := make(map[string]string, perRound)
		for i := 0; i < perRound; i++ {
			id := lifecycleStressConnect(t, m, hostID)
			sess := m.get(id)
			if sess == nil {
				t.Fatalf("round %d session %s missing from manager after Connect", round, id)
			}
			marker := fmt.Sprintf("lifecycle-round-%d-session-%d\n", round, i)
			ids = append(ids, id)
			sessions[id] = sess
			markers[id] = marker
			if err := m.Write(id, marker); err != nil {
				t.Fatalf("round %d Write: %v", round, err)
			}
		}
		for _, id := range ids {
			marker := markers[id]
			waitFor(t, lifecycleStressWaitTimeout, fmt.Sprintf("round %d echo for %s", round, id[:8]), func() bool {
				return strings.Contains(lifecycleStressJoinedData(sink, id), marker)
			})
		}

		lifecycleStressDisconnectAll(t, m, ids)
		closedTotal += perRound
		waitFor(t, lifecycleStressWaitTimeout, fmt.Sprintf("round %d closed events", round), func() bool {
			return sink.count(EventSessionClosed) == closedTotal
		})

		for _, id := range ids {
			if sess := m.get(id); sess != nil {
				t.Fatalf("round %d session %s still registered after close", round, id)
			}
			tl := lifecycleStressSessionTimeline(sink, id)
			if tl.closedCount != 1 || tl.errorCount != 0 || tl.dataCount == 0 {
				t.Fatalf("round %d session %s timeline = %+v, want 1 close, 0 errors, data", round, id, tl)
			}
			if tl.lastData >= tl.closed {
				t.Fatalf("round %d session %s data arrived after closed (lastData=%d closed=%d)", round, id, tl.lastData, tl.closed)
			}
			snap := sessions[id].batcher.snapshot()
			if !snap.Closed || snap.Discarded {
				t.Fatalf("round %d session %s batcher snapshot = %+v, want closed and not discarded", round, id, snap)
			}
			if snap.EmitBytes != snap.RecvBytes || snap.EmitBytes == 0 || snap.SinkCalls == 0 {
				t.Fatalf("round %d session %s batcher snapshot = %+v, want all received bytes emitted", round, id, snap)
			}
		}
		if gotSessions, gotInflight := lifecycleStressManagerSizes(m); gotSessions != 0 || gotInflight != 0 {
			t.Fatalf("round %d manager state = %d sessions, %d inflight, want 0/0", round, gotSessions, gotInflight)
		}
		waitFor(t, lifecycleStressWaitTimeout, fmt.Sprintf("round %d server sessions released", round), func() bool {
			return srv.ActiveSessions() == 0
		})
	}
	if got := sink.count(EventSessionError); got != 0 {
		t.Fatalf("session:error emitted %d times across clean rounds, want 0", got)
	}
}

// TestManagerLifecycleStressDisposeRounds repeatedly connects real sessions,
// waits for echoed output, and tears the manager down with DisposeAll. Quiet
// teardown must discard batchers, emit no closed/error events, and release
// both manager state and server-side session channels.
func TestManagerLifecycleStressDisposeRounds(t *testing.T) {
	rounds, perRound := lifecycleStressConfig(t)
	srv := sshtest.New(t)
	srv.SetPasswordOK(func(user, pass string) bool { return true })
	t.Cleanup(srv.CloseConnections)
	h := hosts.New(t.TempDir())
	hostID := addHost(t, h, "lab", srv.Addr, "user")
	k := knownhosts.New(t.TempDir())
	host, port := splitHostPort(t, srv.Addr)
	if err := k.Remember(host, port, srv.HostKeyFingerprint()); err != nil {
		t.Fatalf("Remember: %v", err)
	}

	for round := 0; round < rounds; round++ {
		sink := &recordSink{}
		m := New(Deps{Hosts: h, HostKeys: k, Sink: sink})
		t.Cleanup(m.DisposeAll)
		ids := make([]string, 0, perRound)
		sessions := make(map[string]*Session, perRound)
		for i := 0; i < perRound; i++ {
			id := lifecycleStressConnect(t, m, hostID)
			sess := m.get(id)
			if sess == nil {
				t.Fatalf("round %d session %s missing from manager after Connect", round, id)
			}
			ids = append(ids, id)
			sessions[id] = sess
			marker := fmt.Sprintf("dispose-round-%d-session-%d\n", round, i)
			if err := m.Write(id, marker); err != nil {
				t.Fatalf("round %d Write: %v", round, err)
			}
			waitFor(t, lifecycleStressWaitTimeout, fmt.Sprintf("round %d echo for %s", round, id[:8]), func() bool {
				return strings.Contains(lifecycleStressJoinedData(sink, id), marker)
			})
		}

		done := make(chan struct{})
		go func() {
			m.DisposeAll()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(lifecycleStressWaitTimeout):
			t.Fatalf("round %d timed out waiting for DisposeAll", round)
		}

		for _, id := range ids {
			tl := lifecycleStressSessionTimeline(sink, id)
			if tl.closedCount != 0 || tl.errorCount != 0 {
				t.Fatalf("round %d session %s emitted closed/error during quiet dispose: %+v", round, id, tl)
			}
			snap := sessions[id].batcher.snapshot()
			if !snap.Closed || !snap.Discarded {
				t.Fatalf("round %d session %s batcher snapshot = %+v, want closed and discarded", round, id, snap)
			}
			if sess := m.get(id); sess != nil {
				t.Fatalf("round %d session %s still registered after DisposeAll", round, id)
			}
		}
		if gotSessions, gotInflight := lifecycleStressManagerSizes(m); gotSessions != 0 || gotInflight != 0 {
			t.Fatalf("round %d manager state = %d sessions, %d inflight, want 0/0", round, gotSessions, gotInflight)
		}
		waitFor(t, lifecycleStressWaitTimeout, fmt.Sprintf("round %d server sessions released", round), func() bool {
			return srv.ActiveSessions() == 0
		})
	}
}

func lifecycleStressChunk(index int, stream byte, seq int) []byte {
	header := fmt.Sprintf("S%06d:%c%02d:", index, stream, seq)
	filler := lifecycleStressChunkSize - len(header) - 1
	if filler < 0 {
		filler = 0
	}
	pad := "x"
	if stream == 'E' {
		pad = "e"
	}
	return []byte(header + strings.Repeat(pad, filler) + "\n")
}

// lifecycleStressMixedShell waits for the client trigger byte, then emits
// interleaved stdout/stderr chunks and exits cleanly.
func lifecycleStressMixedShell(next *atomic.Int64) func(ssh.Channel, <-chan *ssh.Request) {
	return func(ch ssh.Channel, reqs <-chan *ssh.Request) {
		accepted := make(chan struct{})
		var once sync.Once
		go func() {
			for req := range reqs {
				ok := req.Type == "pty-req" || req.Type == "shell" || req.Type == "exec"
				_ = req.Reply(ok, nil)
				if req.Type == "shell" {
					once.Do(func() { close(accepted) })
				}
			}
		}()
		select {
		case <-accepted:
		case <-time.After(lifecycleStressWaitTimeout):
			_ = ch.Close()
			return
		}
		var trigger [2]byte
		if _, err := io.ReadFull(ch, trigger[:]); err != nil {
			_ = ch.Close()
			return
		}
		index := int(next.Add(1) - 1)
		for seq := 0; seq < lifecycleStressChunksPerStream; seq++ {
			if _, err := ch.Write(lifecycleStressChunk(index, 'O', seq)); err != nil {
				_ = ch.Close()
				return
			}
			if _, err := ch.Stderr().Write(lifecycleStressChunk(index, 'E', seq)); err != nil {
				_ = ch.Close()
				return
			}
		}
		_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
		_ = ch.Close()
	}
}

// TestManagerLifecycleStressMixedOutputStreams connects several sessions at
// once and triggers concurrent stdout/stderr output on every session. Each
// session must receive exactly its own complete bytes, with all data events
// preceding session:closed and the production batcher fully drained.
func TestManagerLifecycleStressMixedOutputStreams(t *testing.T) {
	rounds, sessionsPerRound := lifecycleStressConfig(t)
	srv := sshtest.New(t)
	srv.SetPasswordOK(func(user, pass string) bool { return true })
	var shellSeq atomic.Int64
	srv.SetOnShell(lifecycleStressMixedShell(&shellSeq))
	t.Cleanup(srv.CloseConnections)

	h := hosts.New(t.TempDir())
	hostID := addHost(t, h, "lab", srv.Addr, "user")
	k := knownhosts.New(t.TempDir())
	host, port := splitHostPort(t, srv.Addr)
	if err := k.Remember(host, port, srv.HostKeyFingerprint()); err != nil {
		t.Fatalf("Remember: %v", err)
	}

	const expectedBytes = lifecycleStressChunksPerStream * 2 * lifecycleStressChunkSize
	for round := 0; round < rounds; round++ {
		sink := &recordSink{}
		m := New(Deps{Hosts: h, HostKeys: k, Sink: sink})
		t.Cleanup(m.DisposeAll)
		ids := make([]string, 0, sessionsPerRound)
		sessions := make(map[string]*Session, sessionsPerRound)
		for i := 0; i < sessionsPerRound; i++ {
			id := lifecycleStressConnect(t, m, hostID)
			sess := m.get(id)
			if sess == nil {
				t.Fatalf("round %d session %s missing from manager after Connect", round, id)
			}
			ids = append(ids, id)
			sessions[id] = sess
		}

		writeErrs := make(chan error, len(ids))
		for _, id := range ids {
			id := id
			go func() { writeErrs <- m.Write(id, "go") }()
		}
		for range ids {
			select {
			case err := <-writeErrs:
				if err != nil {
					t.Fatalf("round %d trigger Write: %v", round, err)
				}
			case <-time.After(lifecycleStressWaitTimeout):
				t.Fatalf("round %d timed out waiting for trigger Write", round)
			}
		}

		waitFor(t, lifecycleStressWaitTimeout, fmt.Sprintf("round %d closed events", round), func() bool {
			return sink.count(EventSessionClosed) == len(ids)
		})

		seenIndices := make(map[int]string, len(ids))
		for _, id := range ids {
			tl := lifecycleStressSessionTimeline(sink, id)
			if tl.closedCount != 1 || tl.errorCount != 0 {
				t.Fatalf("round %d session %s timeline = %+v, want 1 close and 0 errors", round, id, tl)
			}
			if tl.dataCount == 0 || tl.lastData >= tl.closed {
				t.Fatalf("round %d session %s data/close order = %+v, want data before close", round, id, tl)
			}
			joined := lifecycleStressJoinedData(sink, id)
			if len(joined) != expectedBytes {
				t.Fatalf("round %d session %s received %d bytes, want %d", round, id, len(joined), expectedBytes)
			}
			markers := lifecycleStressMarker.FindAllStringSubmatch(joined, -1)
			if len(markers) != lifecycleStressChunksPerStream*2 {
				t.Fatalf("round %d session %s found %d chunk markers, want %d", round, id, len(markers), lifecycleStressChunksPerStream*2)
			}
			indexText := strings.SplitN(markers[0][0], ":", 2)[0]
			for _, match := range markers {
				if got := strings.SplitN(match[0], ":", 2)[0]; got != indexText {
					t.Fatalf("round %d session %s mixed output markers %s and %s", round, id, indexText, got)
				}
			}
			index, err := strconv.Atoi(strings.TrimPrefix(indexText, "S"))
			if err != nil {
				t.Fatalf("round %d session %s marker %q: %v", round, id, indexText, err)
			}
			if other, ok := seenIndices[index]; ok {
				t.Fatalf("round %d sessions %s and %s share server shell %d", round, other, id, index)
			}
			seenIndices[index] = id
			for seq := 0; seq < lifecycleStressChunksPerStream; seq++ {
				for _, stream := range []byte{'O', 'E'} {
					chunk := string(lifecycleStressChunk(index, stream, seq))
					if got := strings.Count(joined, chunk); got != 1 {
						t.Fatalf("round %d session %s chunk %c%02d count = %d, want 1", round, id, stream, seq, got)
					}
				}
			}
			snap := sessions[id].batcher.snapshot()
			if !snap.Closed || snap.Discarded {
				t.Fatalf("round %d session %s batcher snapshot = %+v, want closed and not discarded", round, id, snap)
			}
			if snap.RecvBytes != expectedBytes || snap.EmitBytes != expectedBytes || snap.SinkCalls == 0 {
				t.Fatalf("round %d session %s batcher snapshot = %+v, want all %d bytes emitted", round, id, snap, expectedBytes)
			}
		}
		if got := sink.count(EventSessionError); got != 0 {
			t.Fatalf("round %d session:error emitted %d times, want 0", round, got)
		}
		if gotSessions, gotInflight := lifecycleStressManagerSizes(m); gotSessions != 0 || gotInflight != 0 {
			t.Fatalf("round %d manager state = %d sessions, %d inflight, want 0/0", round, gotSessions, gotInflight)
		}
		waitFor(t, lifecycleStressWaitTimeout, fmt.Sprintf("round %d server sessions released", round), func() bool {
			return srv.ActiveSessions() == 0
		})
	}
}
