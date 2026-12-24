package sessions

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"
)

// retainingSink deliberately keeps the exact slice passed by the worker
// without copying it. The batcher must never reuse or mutate a delivered
// buffer, even after later chunks force new pending allocations and queue
// activity.
type retainingSink struct {
	mu     sync.Mutex
	chunks [][]byte
}

func (s *retainingSink) emit(data []byte) {
	s.mu.Lock()
	s.chunks = append(s.chunks, data)
	s.mu.Unlock()
}

func (s *retainingSink) snapshot() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]byte, len(s.chunks))
	copy(out, s.chunks)
	return out
}

func TestBatcherSinkRetainsOutputAfterLaterChunks(t *testing.T) {
	sink := &retainingSink{}
	b := newOutputBatcher(time.Hour, 8, sink.emit)
	chunks := [][]byte{
		[]byte("01234567"),
		[]byte("abcdefgh"),
		[]byte("ABCDEFGH"),
		[]byte("12345678"),
		[]byte("中文输出"),
		[]byte("tail"),
	}
	for _, ch := range chunks {
		p := append([]byte(nil), ch...) // caller may mutate after Add returns
		b.Add(p)
		for i := range p {
			p[i] = 0
		}
	}
	b.Close()

	got := sink.snapshot()
	if len(got) == 0 {
		t.Fatal("no output delivered")
	}
	for i, ch := range got {
		if len(ch) == 0 {
			t.Fatalf("retained chunk %d unexpectedly empty", i)
		}
		for j, c := range ch {
			if c == 0 {
				t.Fatalf("retained chunk %d byte %d was mutated/aliased: %q", i, j, ch)
			}
		}
	}
	if combined := bytes.Join(got, nil); !bytes.Equal(combined, bytes.Join(chunks, nil)) {
		t.Fatalf("retained combined output = %q, want %q", combined, bytes.Join(chunks, nil))
	}
}

func TestBatcherSinkRetainsSanitizedChunks(t *testing.T) {
	sink := &retainingSink{}
	b := newOutputBatcher(time.Hour, 6, sink.emit)
	chunks := [][]byte{
		[]byte("ok\xff\xfeend"),
		[]byte("\xe4\xbd"), // partial rune withheld until next Add
		[]byte("\xa0!"),
		[]byte("next\x80\x80\x80run"),
	}
	for _, ch := range chunks {
		b.Add(ch)
	}
	b.Close()

	got := sink.snapshot()
	var combined strings.Builder
	for _, ch := range got {
		combined.Write(ch)
	}
	want := "ok\uFFFDend你!next\uFFFDrun" // consecutive invalid bytes form one U+FFFD
	if combined.String() != want {
		t.Fatalf("sanitized output = %q, want %q", combined.String(), want)
	}
}

func TestBatcherTakeDoesNotMutateEarlierOutput(t *testing.T) {
	sink := &retainingSink{}
	// Small trigger so one large pending buffer is emitted in many batches,
	// exercising both handoff and in-place pending compaction.
	b := newOutputBatcher(time.Hour, 16, sink.emit)
	b.maxBatch = 16
	payload := bytes.Repeat([]byte("ab中文"), 64)
	b.Add(payload)
	b.Close()

	got := sink.snapshot()
	if !bytes.Equal(bytes.Join(got, nil), payload) {
		t.Fatalf("output lost or mutated bytes: got %d want %d", len(bytes.Join(got, nil)), len(payload))
	}
	for i, ch := range got {
		if len(ch) > 16 {
			t.Fatalf("chunk %d len %d exceeds maxBatch 16", i, len(ch))
		}
	}
}

func TestBatcherSanitizesInvalidUTF8LikeStringsToValidUTF8(t *testing.T) {
	cases := []string{
		"plain ascii",
		"valid 中文 🚀 ok",
		"\xff",
		"a\x80\x80\x80b",
		"ok\xff\xfeend",
		"\xe4\xbd",     // truncated 你
		"\xed\xa0\x80", // surrogate encoding
		"\xc0\xaf",     // overlong slash
		"x\xf0\x9f\x9a\x80y",
		"\xff中\x80\x80文\xe4",
	}
	for _, tc := range cases {
		sink := &retainingSink{}
		b := newOutputBatcher(time.Hour, 1<<20, sink.emit)
		b.Add([]byte(tc))
		b.Close()

		got := string(bytes.Join(sink.snapshot(), nil))
		if want := strings.ToValidUTF8(tc, "\uFFFD"); got != want {
			t.Fatalf("input %q: got %q, want %q", tc, got, want)
		}
	}
}

func TestBatcherLargeAddSplitsWithoutAliasingOrPinning(t *testing.T) {
	sink := &retainingSink{}
	b := newOutputBatcher(time.Hour, 16, sink.emit)
	b.maxBatch = 16
	payload := bytes.Repeat([]byte("ab中文"), 4096)
	b.Add(payload)
	b.Close()

	got := sink.snapshot()
	if !bytes.Equal(bytes.Join(got, nil), payload) {
		t.Fatal("output lost, reordered, or mutated bytes")
	}
	for i, ch := range got {
		if len(ch) == 0 || len(ch) > 16 {
			t.Fatalf("chunk %d len %d outside (0,16]", i, len(ch))
		}
		if cap(ch) > 2*len(ch)+64 {
			t.Fatalf("chunk %d pins oversized backing array: len=%d cap=%d", i, len(ch), cap(ch))
		}
	}
}

func TestBatcherAfterBurstTinyInteractiveReadsStaySmall(t *testing.T) {
	sink := &retainingSink{}
	b := newSessionBatcher(sink.emit)
	b.mu.Lock()
	b.interval = time.Hour // prevent the short production timer from firing mid-assert
	b.mu.Unlock()
	t.Cleanup(func() { b.Discard() })

	burst := bytes.Repeat([]byte("x"), maxFlushBytes)
	b.Add(burst)

	const cycles = 32
	tiny := []byte("a")
	var want bytes.Buffer
	want.Write(burst)
	for i := 0; i < cycles; i++ {
		b.Add(tiny)

		b.mu.Lock()
		hint := b.pendingHint
		pendingLen := len(b.pending)
		pendingCap := cap(b.pending)
		if b.timer != nil {
			b.timer.Stop()
		}
		b.mu.Unlock()
		if hint != 0 {
			t.Fatalf("cycle %d: pendingHint = %d after tiny Add, want 0", i, hint)
		}
		if pendingCap > 2*pendingLen+64 {
			t.Fatalf("cycle %d: tiny pending pins cap=%d for len=%d", i, pendingCap, pendingLen)
		}
		b.onTimer() // deterministic timer flush without wall-clock waits
		want.Write(tiny)
	}
	b.Close()

	got := bytes.Join(sink.snapshot(), nil)
	if !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("after-burst output = %d bytes, want %d", len(got), want.Len())
	}
}

func TestBatcherSplitCompactsCapSizedTail(t *testing.T) {
	b := newOutputBatcher(time.Hour, 1<<20, func([]byte) {})
	b.maxBatch = 16
	t.Cleanup(func() { b.Discard() })

	b.mu.Lock()
	defer b.mu.Unlock()
	b.pending = make([]byte, 100000)[:32]
	out := b.takeLocked(16, false)
	if len(out) != 16 {
		t.Fatalf("taken len = %d, want 16", len(out))
	}
	if len(b.pending) != 16 || cap(b.pending) != 16 {
		t.Fatalf("cap-sized tail pins backing array: len=%d cap=%d", len(b.pending), cap(b.pending))
	}
}
