package integration

// Phase 1 integration tests with the REAL local embedding model
// (nomic-embed-text-v1.5 via the llama-server sidecar). They cover the
// acceptance criteria that only mean something with real vectors:
//
//	AC-13  kb_search finds each Q7 answer in its top 3 hits
//	AC-14  kb_search_with_context has each Q7 answer in its response
//	AC-15  kb_recall finds each Q7 answer in its top 3, at turn 310 or 455
//	AC-40  speed: first index < 10 s, recall p95 < 100 ms, append sync < 2 s
//
// and record the embedding sidecar's memory use for the phase 1 report.
//
// They skip unless CONDUIT_IT_MODEL names the GGUF file (the model is never
// downloaded by a test) and llama-server is on PATH. CONDUIT_IT_DOCS may name
// a folder of real documents (DOCS43); otherwise the small built-in set is
// used. CONDUIT_IT_REPORT may name a file to append the measurements to.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/simpleflo/conduit/internal/config"
	"github.com/simpleflo/conduit/internal/kb"
	"github.com/simpleflo/conduit/internal/kbservice"
	"github.com/simpleflo/conduit/internal/testfix"
)

type modelEnv struct {
	cfg     *config.Config
	svc     *kbservice.Service
	t600    string
	chatSrc string
	report  map[string]any
}

func newModelEnv(t *testing.T) *modelEnv {
	t.Helper()
	model := os.Getenv("CONDUIT_IT_MODEL")
	if model == "" {
		t.Skip("set CONDUIT_IT_MODEL to the nomic-embed-text GGUF path to run the real-model tests")
	}
	if _, err := os.Stat(model); err != nil {
		t.Skipf("model file not found: %v", err)
	}
	if _, err := exec.LookPath("llama-server"); err != nil {
		t.Skip("llama-server not on PATH")
	}

	dir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.DataDir = dir
	cfg.DBPath = filepath.Join(dir, "kb.db")
	cfg.Embed.Provider = config.EmbedProviderLlamaServer
	cfg.Embed.LlamaServer.ModelPath = model
	cfg.Embed.LlamaServer.IdleTimeout = time.Minute
	cfg.Telemetry.LocalQueryLog = false

	svc, err := kbservice.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	if !svc.SemanticAvailable() {
		t.Fatalf("semantic search not available: %+v", svc.EmbedInfo())
	}
	return &modelEnv{cfg: cfg, svc: svc, report: map[string]any{}}
}

func (e *modelEnv) indexAll(t *testing.T) time.Duration {
	t.Helper()
	ctx := context.Background()
	chatDir, docDir := t.TempDir(), os.Getenv("CONDUIT_IT_DOCS")
	e.t600, _ = testfix.WriteFile(chatDir, "team-thread-2026-11.jsonl", testfix.ClaudeCodeJSONL(testfix.Thread(600), "Team thread Nov 2026"))
	if docDir == "" {
		docDir = t.TempDir()
		for name, body := range testfix.SmallDocs {
			testfix.WriteFile(docDir, name, body)
		}
	}
	chat, err := e.svc.AddSource(ctx, kb.AddSourceRequest{Path: chatDir, Profile: kb.SourceProfileChat})
	if err != nil {
		t.Fatal(err)
	}
	e.chatSrc = chat.SourceID
	docs, err := e.svc.AddSource(ctx, kb.AddSourceRequest{Path: docDir})
	if err != nil {
		t.Fatal(err)
	}

	// Warm the model server first: AC-40 measures indexing with it warm.
	if _, err := e.svc.Embedder().Embed(ctx, "warm up"); err != nil {
		t.Fatalf("embedding model did not answer: %v", err)
	}

	start := time.Now()
	res, err := e.svc.Sync(ctx, chat.SourceID, false)
	if err != nil {
		t.Fatal(err)
	}
	chatIndex := time.Since(start)
	if res.SemanticErrors != 0 {
		t.Fatalf("semantic errors while indexing T600: %d", res.SemanticErrors)
	}
	dres, err := e.svc.Sync(ctx, docs.SourceID, false)
	if err != nil {
		t.Fatal(err)
	}
	if dres.SemanticErrors != 0 {
		t.Fatalf("semantic errors while indexing documents: %d", dres.SemanticErrors)
	}
	return chatIndex
}

func TestPhase1Model_Q7AndSpeed(t *testing.T) {
	e := newModelEnv(t)
	ctx := context.Background()

	chatIndex := e.indexAll(t)
	e.report["t600_first_index_seconds"] = chatIndex.Seconds()
	if chatIndex > 10*time.Second {
		speedFail(t, "AC-40: first index of T600 took %v, want < 10s", chatIndex)
	}

	type row struct {
		ID, Tool string
		Pass     bool
		Rank     int
	}
	var rows []row

	for _, q := range testfix.Q7 {
		// AC-13: kb_search top 3.
		h, _, err := e.svc.SearchHits(ctx, kbservice.SearchHitsRequest{Tool: "kb_search", Query: q.Query})
		if err != nil {
			t.Fatal(err)
		}
		rank := 0
		for i, p := range h.Passages {
			if i < 3 && strings.Contains(p.Text, q.Answer) {
				rank = i + 1
				break
			}
		}
		rows = append(rows, row{q.ID, "kb_search", rank > 0, rank})
		if rank == 0 {
			t.Errorf("AC-13 %s %q: answer %q not in kb_search top 3", q.ID, q.Query, q.Answer)
		}

		// AC-14: kb_search_with_context response holds the answer.
		ch, err := e.svc.ContextSearch(ctx, kbservice.ContextSearchRequest{Query: q.Query})
		if err != nil {
			t.Fatal(err)
		}
		ok := strings.Contains(kbservice.RenderContext(ch), q.Answer)
		rows = append(rows, row{q.ID, "kb_search_with_context", ok, 0})
		if !ok {
			t.Errorf("AC-14 %s %q: answer %q not in the prompt-ready response", q.ID, q.Query, q.Answer)
		}

		// AC-15: kb_recall top 3, and the hit covers the needle turn.
		rh, err := e.svc.Recall(ctx, kbservice.RecallRequest{Query: q.Query})
		if err != nil {
			t.Fatal(err)
		}
		rank = 0
		for i, p := range rh.Passages {
			if i < 3 && strings.Contains(p.Text, q.Answer) && p.TurnStart <= q.Turn && p.TurnEnd >= q.Turn {
				rank = i + 1
				break
			}
		}
		rows = append(rows, row{q.ID, "kb_recall", rank > 0, rank})
		if rank == 0 {
			t.Errorf("AC-15 %s %q: answer not in kb_recall top 3 at turn %d", q.ID, q.Query, q.Turn)
		}
	}
	e.report["q7"] = rows

	// AC-40: recall latency, 100 calls, model warm.
	var lat []time.Duration
	queries := []string{"staging proxy port", "refund rounding bug", "who owns the proxy", "VPN upgrade March", "reconcile ledger"}
	for i := 0; i < 100; i++ {
		start := time.Now()
		if _, err := e.svc.Recall(ctx, kbservice.RecallRequest{Query: queries[i%len(queries)]}); err != nil {
			t.Fatal(err)
		}
		lat = append(lat, time.Since(start))
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	p95 := lat[94]
	e.report["recall_p50_ms"] = float64(lat[49].Microseconds()) / 1000
	e.report["recall_p95_ms"] = float64(p95.Microseconds()) / 1000
	if p95 > 100*time.Millisecond {
		speedFail(t, "AC-40: recall p95 = %v, want < 100ms", p95)
	}

	// AC-40: append 10 turns, sync < 2 s.
	f, err := os.OpenFile(e.t600, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, tr := range testfix.ThreadFrom(99, 601, 610, testfix.ThreadStart.Add(1200*time.Minute)) {
		f.WriteString(testfix.ClaudeCodeLine(tr) + "\n")
	}
	f.Close()
	start := time.Now()
	res, err := e.svc.Sync(ctx, e.chatSrc, false)
	if err != nil {
		t.Fatal(err)
	}
	appendSync := time.Since(start)
	e.report["append_sync_seconds"] = appendSync.Seconds()
	if res.Updated != 1 {
		t.Errorf("append sync updated %d documents", res.Updated)
	}
	if appendSync > 2*time.Second {
		speedFail(t, "AC-40: append sync took %v, want < 2s", appendSync)
	}

	// Memory: the embedding sidecar's resident memory after all of the above.
	if rss, pid := sidecarRSS(e.cfg.DataDir); rss > 0 {
		e.report["sidecar_pid"] = pid
		e.report["sidecar_rss_mb"] = float64(rss) / 1024
		t.Logf("embedding sidecar pid %d RSS %.1f MB", pid, float64(rss)/1024)
	}
	writeReport(t, e.report)
}

// sidecarRSS reads the sidecar's pid from its state file and asks ps for its
// resident set size in KB.
func sidecarRSS(dataDir string) (int, int) {
	var stateFile string
	filepath.Walk(dataDir, func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Name() == "sidecar.json" {
			stateFile = p
		}
		return nil
	})
	if stateFile == "" {
		return 0, 0
	}
	b, err := os.ReadFile(stateFile)
	if err != nil {
		return 0, 0
	}
	var st struct {
		PID int `json:"pid"`
	}
	if json.Unmarshal(b, &st) != nil || st.PID <= 0 {
		return 0, 0
	}
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(st.PID)).Output()
	if err != nil {
		return 0, st.PID
	}
	rss, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	return rss, st.PID
}

func writeReport(t *testing.T, r map[string]any) {
	path := os.Getenv("CONDUIT_IT_REPORT")
	b, _ := json.MarshalIndent(r, "", "  ")
	t.Logf("phase 1 model measurements:\n%s", b)
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Logf("report: %v", err)
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s\n", b)
}

// speedFail fails a speed target, except under the race detector, where the
// numbers are meaningless and only logged.
func speedFail(t *testing.T, format string, args ...any) {
	t.Helper()
	if raceEnabled {
		t.Logf("(race build, not enforced) "+format, args...)
		return
	}
	t.Errorf(format, args...)
}
