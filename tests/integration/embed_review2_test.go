package integration

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"idp-cmi/internal/embedding"
)

// badStatusEmbedder answers every call that holds the text marked badMemory with a status (500: the server chokes on that text), and
// every other call as the inner embedder does. It records the sizes of the calls.
type badStatusEmbedder struct {
	inner  embedding.Embedder
	status int
	mu     sync.Mutex
	sizes  []int
}

func (b *badStatusEmbedder) Model() string { return b.inner.Model() }
func (b *badStatusEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	b.mu.Lock()
	b.sizes = append(b.sizes, len(texts))
	b.mu.Unlock()
	for _, t := range texts {
		if strings.Contains(t, badMemory) {
			return nil, &embedding.StatusError{Status: b.status}
		}
	}
	return b.inner.Embed(ctx, texts)
}

// D88: one text that always gets a 5xx must not keep the others from their vectors, in a batch of 11 or of 130.
func TestOneTextThatAlwaysGets500DoesNotStallTheOthers(t *testing.T) {
	for _, good := range []int{10, 129} {
		t.Run(fmt.Sprint(good+1, " texts"), func(t *testing.T) {
			e := newEnv(t)
			ordersSource(e)
			e.store.Embedder = nil
			e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:700", "subject", "carol", badMemory+" always 500", "internal", e.now.Add(-time.Hour)))
			writeMemories(e, good, 7000)
			em := &badStatusEmbedder{inner: e.embedder, status: 500}
			e.store.Embedder = em
			conn := ownerConn(t, e)
			ctx := context.Background()
			for round := 0; round < 3; round++ {
				if _, err := e.store.Project(ctx, 200); err != nil {
					t.Fatalf("round %d: %v", round, err)
				}
			}
			if n := count(t, conn, `SELECT count(*) FROM memory_records WHERE embedding IS NOT NULL`); n != good {
				t.Fatalf("%d of %d good texts have a vector after 3 rounds", n, good)
			}
			s := readRefusalState(t, conn)
			if s.badAttempts < 1 || !s.badHasRetry || s.badError != "" || s.badHasVector {
				t.Fatalf("the bad text must carry its transient attempts and retry time: %+v", s)
			}
			if s.pendingEvents != 0 {
				t.Fatalf("%d events pending", s.pendingEvents)
			}
			// a record written later gets its vector too
			writeMemories(e, 1, 8000)
			if _, err := e.store.Project(ctx, 200); err != nil {
				t.Fatal(err)
			}
			if n := count(t, conn, `SELECT count(*) FROM memory_records WHERE embedding IS NOT NULL`); n != good+1 {
				t.Fatalf("the record written later has no vector (%d)", n)
			}
		})
	}
}

// realTokens is a stand-in for the real tokenizer on the texts that fooled the estimate: one token for a CJK rune, an ASCII digit
// and an ASCII punctuation mark or symbol, one per four bytes of the rest.
func realTokens(text string) int {
	n, other := 0, 0
	for _, r := range text {
		switch {
		case unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul), r < 128 && (unicode.IsDigit(r) || unicode.IsPunct(r) || unicode.IsSymbol(r)):
			n++
		default:
			other += len(string(r))
		}
	}
	return n + (other+3)/4
}

type realTokensEmbedder struct {
	inner   embedding.Embedder
	mu      sync.Mutex
	refused int
	sizes   []int
}

func (m *realTokensEmbedder) Model() string { return m.inner.Model() }
func (m *realTokensEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sizes = append(m.sizes, len(texts))
	for _, t := range texts {
		if realTokens(t) > 2048 {
			m.refused++
			return nil, &embedding.StatusError{Status: 413}
		}
	}
	return m.inner.Embed(ctx, texts)
}

func TestDigitsIdsJSONAndCodeAreCutSoThatTheServerDoesNotRefuseThem(t *testing.T) {
	uuids := strings.Repeat("3f2b8c1e-7d4a-4b9e-9c21-5a6d8e0f1b23 ", 400)
	json := strings.Repeat(`{"id":42,"ok":true,"tags":["a","b"],"n":null},`, 400)
	code := strings.Repeat("for (i = 0; i < n; i++) { x[i] = f(a, b) + 1; }\n", 300)
	for name, text := range map[string]string{"digits": strings.Repeat("0123456789", 700), "uuids": uuids, "json": json, "code": code} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			ordersSource(e)
			e.store.Embedder = nil
			e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:900", "subject", "carol", text, "internal", e.now))
			m := &realTokensEmbedder{inner: e.embedder}
			e.store.Embedder = m
			conn := ownerConn(t, e)
			if _, err := e.store.Project(context.Background(), 10); err != nil {
				t.Fatal(err)
			}
			if m.refused != 0 {
				t.Fatalf("the server refused the text (%d times)", m.refused)
			}
			if n := count(t, conn, `SELECT count(*) FILTER (WHERE embedding IS NOT NULL AND embed_error IS NULL) FROM memory_records`); n != 1 {
				t.Fatalf("no vector (%d)", n)
			}
		})
	}
}

// the estimate can be wrong for a text it does not know: a 413 on a memory text is tried once more at half the budget before it is permanent
type longTextEmbedder struct {
	inner embedding.Embedder
	mu    sync.Mutex
	sizes []int
}

func (m *longTextEmbedder) Model() string { return m.inner.Model() }
func (m *longTextEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	m.mu.Lock()
	m.sizes = append(m.sizes, len(texts))
	m.mu.Unlock()
	for _, t := range texts {
		if len([]rune(t)) > 4000 && t != embedding.ProbeText {
			return nil, &embedding.StatusError{Status: 413}
		}
	}
	return m.inner.Embed(ctx, texts)
}

func TestA413OnAMemoryTextIsTriedOnceAtHalfTheBudget(t *testing.T) {
	for _, pass := range []string{"projection", "backfill"} {
		t.Run(pass, func(t *testing.T) {
			e := newEnv(t)
			ordersSource(e)
			e.store.Embedder = nil
			e.must(201, "POST", "/v1/memory/records", "bob", memory("orders", "order:950", "subject", "carol", strings.Repeat("abcdefg ", 875), "internal", e.now)) // 7000 characters: about 1750 estimated tokens, sent whole, refused over 4000
			e.store.Embedder = &longTextEmbedder{inner: e.embedder}
			conn := ownerConn(t, e)
			var err error
			if pass == "projection" {
				_, err = e.store.Project(context.Background(), 10)
			} else {
				_, err = e.store.BackfillEmbeddings(context.Background(), 10)
			}
			if err != nil {
				t.Fatal(err)
			}
			if n := count(t, conn, `SELECT count(*) FILTER (WHERE embedding IS NOT NULL AND embed_error IS NULL) FROM memory_records`); n != 1 {
				t.Fatalf("the half-budget retry gave no vector (%d)", n)
			}
		})
	}
}

// D91 (D89): an endpoint that answers 400 to everything is found after three texts have failed alone, not after every text has
func TestAnAll400EndpointCostsAtMostFiveRequestsPerRound(t *testing.T) {
	e := newEnv(t)
	ordersSource(e)
	e.store.Embedder = nil
	writeMemories(e, 200, 20000)
	em := &statusEmbedderAll{inner: e.embedder, status: 400}
	e.store.Embedder = em
	ctx := context.Background()
	if _, err := e.store.Project(ctx, 200); err == nil {
		t.Fatal("no error")
	}
	if n := em.calls(); n > 5 {
		t.Fatalf("a projection round against an all-400 endpoint made %d requests, want at most 5 (the batch, three single texts, the probe)", n)
	}
	before := em.calls()
	if _, err := e.store.BackfillEmbeddings(ctx, 100); err == nil {
		t.Fatal("no error")
	}
	if n := em.calls() - before; n > 5 {
		t.Fatalf("a backfill round made %d requests, want at most 5", n)
	}
}
