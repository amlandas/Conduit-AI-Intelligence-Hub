// Package system holds Conduit's system and integration suite: tests that
// drive the real `conduit` binary as a user and an AI client would -- the CLI
// in a fresh home folder, and `conduit mcp kb` over stdio with a real MCP
// client. It grows with each phase.
//
// Phase 1 (this file) covers: chat sources end to end, kb_recall and
// kb_get_passages over the protocol, sync on use across real processes, the
// CLI/MCP parity rule, no network use, ~/.claude never indexed by accident,
// and upgrading a database written by the v2 binary.
//
// The suite is opt-in because it builds binaries and spawns processes:
//
//	CONDUIT_SYSTEM=1                      run it
//	CONDUIT_V2_BIN=/path/to/conduit-v2    also run the upgrade test
//	CONDUIT_IT_MODEL=/path/to/model.gguf  also run the Q7 checks over MCP
//	                                      with the real embedding model
package system

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/simpleflo/conduit/internal/testfix"
)

var (
	buildOnce sync.Once
	binPath   string
	buildErr  error
)

// conduitBin builds the phase 1 binary once per test run.
func conduitBin(t *testing.T) string {
	t.Helper()
	if os.Getenv("CONDUIT_SYSTEM") == "" {
		t.Skip("set CONDUIT_SYSTEM=1 to run the system suite")
	}
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "conduit-system-bin-")
		if err != nil {
			buildErr = err
			return
		}
		binPath = filepath.Join(dir, "conduit")
		_, file, _, _ := runtime.Caller(0)
		root := filepath.Join(filepath.Dir(file), "..", "..")
		cmd := exec.Command("go", "build", "-tags", "fts5", "-o", binPath, "./cmd/conduit")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "CGO_ENABLED=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			buildErr = fmt.Errorf("build: %v\n%s", err, out)
		}
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	return binPath
}

// home is a fresh home folder with a Conduit config.
type home struct {
	t    *testing.T
	dir  string
	bin  string
	data string
}

func newHome(t *testing.T, bin string, config string) *home {
	t.Helper()
	dir := t.TempDir()
	data := filepath.Join(dir, ".conduit")
	os.MkdirAll(data, 0o700)
	if config == "" {
		config = "embed:\n  provider: none\ntelemetry:\n  local_query_log: false\n"
	}
	os.WriteFile(filepath.Join(data, "conduit.yaml"), []byte(config), 0o600)
	return &home{t: t, dir: dir, bin: bin, data: data}
}

func (h *home) env() []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "HOME=") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "HOME="+h.dir)
}

// run runs a conduit command and returns stdout, failing on a non-zero exit.
func (h *home) run(args ...string) string {
	h.t.Helper()
	out, errOut, err := h.runRaw(h.bin, args...)
	if err != nil {
		h.t.Fatalf("conduit %s: %v\nstdout: %s\nstderr: %s", strings.Join(args, " "), err, out, errOut)
	}
	return out
}

func (h *home) runRaw(bin string, args ...string) (string, string, error) {
	cmd := exec.Command(bin, args...)
	cmd.Env = h.env()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

// mcpClient starts `conduit mcp kb` in this home and connects to it.
func (h *home) mcpClient() *mcp.ClientSession {
	cs, _ := h.mcpClientCmd()
	return cs
}

// mcpClientCmd is mcpClient, also returning the server process.
func (h *home) mcpClientCmd() (*mcp.ClientSession, *exec.Cmd) {
	h.t.Helper()
	cmd := exec.Command(h.bin, "mcp", "kb")
	cmd.Env = h.env()
	client := mcp.NewClient(&mcp.Implementation{Name: "phase1-system", Version: "0.0.1"}, nil)
	cs, err := client.Connect(context.Background(), &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		h.t.Fatalf("connect to conduit mcp kb: %v", err)
	}
	h.t.Cleanup(func() { cs.Close() })
	return cs, cmd
}

// rssMB is a process's resident memory in MB, or 0.
func rssMB(pid int) float64 {
	out, err := exec.Command("ps", "-o", "rss=", "-p", fmt.Sprint(pid)).Output()
	if err != nil {
		return 0
	}
	var kb float64
	fmt.Sscan(strings.TrimSpace(string(out)), &kb)
	return kb / 1024
}

func call(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", tool, err)
	}
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			sb.WriteString(tc.Text)
			sb.WriteString("\n")
		}
	}
	return sb.String(), res.IsError
}

// seed writes T600 into a chat folder and the documents into a docs folder,
// adds both and syncs.
func (h *home) seed() (chatDir, t600 string) {
	h.t.Helper()
	chatDir = filepath.Join(h.dir, "chats")
	docDir := filepath.Join(h.dir, "docs")
	t600, _ = testfix.WriteFile(chatDir, "team-thread-2026-11.jsonl", testfix.ClaudeCodeJSONL(testfix.Thread(600), "Team thread Nov 2026"))
	src := os.Getenv("CONDUIT_IT_DOCS")
	if src != "" {
		copyDir(h.t, src, docDir)
	} else {
		for name, body := range testfix.SmallDocs {
			testfix.WriteFile(docDir, name, body)
		}
	}
	h.run("kb", "add", chatDir, "--chat", "--name", "chats")
	h.run("kb", "add", docDir, "--name", "docs")
	h.run("kb", "sync")
	return chatDir, t600
}

func copyDir(t *testing.T, from, to string) {
	t.Helper()
	filepath.Walk(from, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(from, p)
		dst := filepath.Join(to, rel)
		if info.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		b, rerr := os.ReadFile(p)
		if rerr == nil {
			os.WriteFile(dst, b, 0o644)
		}
		return nil
	})
}

var passageIDRe = regexp.MustCompile(`(?m)^passage_id: (chunk_[0-9a-f]+)$`)

// ---------------------------------------------------------------------------
// End to end: add --chat, sync, recall, passages, get_document (AC-01, AC-19,
// AC-23, AC-24, AC-26 at the system level)
// ---------------------------------------------------------------------------

func TestSystem_ChatSourceEndToEnd(t *testing.T) {
	h := newHome(t, conduitBin(t), "")
	_, t600 := h.seed()

	list := h.run("kb", "list", "--json")
	if !strings.Contains(list, `"profile":"chat"`) {
		t.Errorf("kb list does not show the chat profile:\n%s", list)
	}

	out := h.run("kb", "recall", "reconcile_ledger_v3.py")
	if !strings.Contains(out, "reconcile_ledger_v3.py") || !strings.Contains(out, "Path: "+t600) ||
		!strings.Contains(out, "passage_id: chunk_") || !strings.Contains(out, "turns ") {
		t.Errorf("kb recall output:\n%s", out)
	}

	cs := h.mcpClient()
	text, isErr := call(t, cs, "kb_recall", map[string]any{"query": "who owns the staging proxy"})
	if isErr || !strings.Contains(text, "Priya") {
		t.Errorf("kb_recall over MCP:\n%s", text)
	}
	ids := passageIDRe.FindStringSubmatch(text)
	if ids == nil {
		t.Fatal("no passage_id in kb_recall output")
	}
	around, isErr := call(t, cs, "kb_get_passages", map[string]any{"passage_id": ids[1], "before": 1, "after": 1})
	if isErr || len(passageIDRe.FindAllString(around, -1)) != 3 {
		t.Errorf("kb_get_passages around a hit:\n%s", around)
	}
	docID := regexp.MustCompile(`(?m)^document_id: (doc_[0-9a-f]+)$`).FindStringSubmatch(text)[1]
	turns, _ := call(t, cs, "kb_get_passages", map[string]any{"document_id": docID, "from_turn": 453, "to_turn": 457})
	for turn := 453; turn <= 457; turn++ {
		if !strings.Contains(turns, fmt.Sprintf("[%d] ", turn)) {
			t.Errorf("turn %d missing from the by-turns read", turn)
		}
	}
	doc, _ := call(t, cs, "kb_get_document", map[string]any{"document_id": docID})
	if len(doc) > 21500 || !strings.Contains(doc, "kb_get_passages document_id="+docID) {
		t.Errorf("kb_get_document on a 600-turn thread returned %d characters", len(doc))
	}
}

// ---------------------------------------------------------------------------
// AC-28: sync on use in a real server process, nobody runs kb sync
// ---------------------------------------------------------------------------

func TestSystem_AC28_SyncOnUse(t *testing.T) {
	h := newHome(t, conduitBin(t), "embed:\n  provider: none\nkb:\n  sync_interval: 0s\ntelemetry:\n  local_query_log: false\n")
	_, t600 := h.seed()
	cs := h.mcpClient()
	call(t, cs, "kb_stats", map[string]any{})

	f, _ := os.OpenFile(t600, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(testfix.ClaudeCodeLine(testfix.Turn{Index: 601, Role: "user", Time: time.Now().UTC(), Text: "the release codename is mmnnpp5523"}) + "\n")
	f.Close()

	start := time.Now()
	for time.Since(start) < 5*time.Second {
		out, _ := call(t, cs, "kb_lexical_search", map[string]any{"query": "mmnnpp5523"})
		if strings.Contains(out, "passage_id:") {
			t.Logf("appended turn searchable after %v", time.Since(start).Round(time.Millisecond))
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Error("AC-28: appended turn not found within 5 seconds")
}

// AC-29 at the process level: two servers, one data folder, calls at once.
func TestSystem_AC29_TwoServers(t *testing.T) {
	h := newHome(t, conduitBin(t), "embed:\n  provider: none\nkb:\n  sync_interval: 0s\ntelemetry:\n  local_query_log: false\n")
	h.seed()
	a, b := h.mcpClient(), h.mcpClient()
	var wg sync.WaitGroup
	fails := make([]bool, 2)
	for i, cs := range []*mcp.ClientSession{a, b} {
		wg.Add(1)
		go func(i int, cs *mcp.ClientSession) {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "kb_recall", Arguments: map[string]any{"query": "staging proxy"}})
				if err != nil || res.IsError {
					fails[i] = true
				}
			}
		}(i, cs)
	}
	wg.Wait()
	if fails[0] || fails[1] {
		t.Error("a tool call failed while two servers shared one data folder")
	}
	stats := h.run("kb", "stats")
	if !strings.Contains(stats, "chats") {
		t.Errorf("stats after concurrent servers:\n%s", stats)
	}
}

// ---------------------------------------------------------------------------
// AC-39: the CLI and the MCP tool return the same passages in the same order
// ---------------------------------------------------------------------------

func TestSystem_AC39_CLIAndMCPAgree(t *testing.T) {
	h := newHome(t, conduitBin(t), "")
	h.seed()
	cs := h.mcpClient()
	for _, q := range testfix.Q7 {
		out := h.run("kb", "recall", q.Query, "--json")
		var resp struct {
			Passages []struct {
				PassageID string `json:"passage_id"`
			} `json:"passages"`
		}
		if err := json.Unmarshal([]byte(out), &resp); err != nil {
			t.Fatalf("recall --json: %v\n%s", err, out)
		}
		var cli []string
		for _, p := range resp.Passages {
			cli = append(cli, p.PassageID)
		}
		text, _ := call(t, cs, "kb_recall", map[string]any{"query": q.Query})
		var viaMCP []string
		for _, m := range passageIDRe.FindAllStringSubmatch(text, -1) {
			viaMCP = append(viaMCP, m[1])
		}
		if strings.Join(cli, ",") != strings.Join(viaMCP, ",") {
			t.Errorf("%s: CLI %v vs MCP %v", q.ID, cli, viaMCP)
		}
	}
	// B12: CLI search uses the fallback ladder: a query with one unknown word
	// still finds the refund passages.
	out := h.run("kb", "search", "refund rounding zzzunmatched")
	if strings.Contains(out, "No results found") {
		t.Errorf("CLI search has no fallback ladder:\n%s", out)
	}
}

// ---------------------------------------------------------------------------
// AC-33: no network. Sync, recall and passage reads run inside a macOS
// sandbox that denies every IP connection.
// ---------------------------------------------------------------------------

func TestSystem_AC33_NoNetwork(t *testing.T) {
	bin := conduitBin(t)
	if runtime.GOOS != "darwin" {
		t.Skip("uses macOS sandbox-exec")
	}
	if _, err := exec.LookPath("sandbox-exec"); err != nil {
		t.Skip("sandbox-exec not available")
	}
	h := newHome(t, bin, "")
	chatDir := filepath.Join(h.dir, "chats")
	testfix.WriteFile(chatDir, "t.jsonl", testfix.ClaudeCodeJSONL(testfix.Thread(600), ""))
	h.run("kb", "add", chatDir, "--chat")

	profile := "(version 1)(allow default)(deny network-outbound (remote ip))(deny network-inbound (local ip))"
	sandboxed := func(args ...string) string {
		all := append([]string{"-p", profile, bin}, args...)
		cmd := exec.Command("sandbox-exec", all...)
		cmd.Env = h.env()
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		if err := cmd.Run(); err != nil {
			t.Fatalf("sandboxed conduit %v: %v\n%s\n%s", args, err, out.String(), errb.String())
		}
		return out.String()
	}
	sandboxed("kb", "sync")
	out := sandboxed("kb", "recall", "staging proxy port", "--json")
	if !strings.Contains(out, "7443") {
		t.Errorf("sandboxed recall did not find the answer:\n%s", out)
	}
	var resp struct {
		Passages []struct {
			DocumentID string `json:"document_id"`
		} `json:"passages"`
	}
	json.Unmarshal([]byte(out), &resp)
	if len(resp.Passages) == 0 {
		t.Fatal("no passages")
	}
	sandboxed("kb", "passages", "--doc", resp.Passages[0].DocumentID, "--turns", "450-460")

	// The sandbox really does deny the network (otherwise this test proves
	// nothing): curl to a public address must fail inside it.
	if _, err := exec.LookPath("curl"); err == nil {
		cmd := exec.Command("sandbox-exec", "-p", profile, "curl", "-sS", "--max-time", "3", "http://1.1.1.1")
		if cmd.Run() == nil {
			t.Error("the sandbox allowed a network connection; AC-33 is not being tested")
		}
	}
}

// ---------------------------------------------------------------------------
// AC-34: a documents folder never pulls in ~/.claude, and a forbidden folder
// is refused with --chat as without it.
// ---------------------------------------------------------------------------

func TestSystem_AC34_PrivateFolders(t *testing.T) {
	h := newHome(t, conduitBin(t), "")
	claude := filepath.Join(h.dir, ".claude", "projects", "x")
	testfix.WriteFile(claude, "session.jsonl", testfix.ClaudeCodeJSONL(testfix.Thread(20), ""))
	testfix.WriteFile(filepath.Join(h.dir, ".claude"), "CLAUDE.md", "# secret notes\n")
	docs := filepath.Join(h.dir, "Documents", "notes")
	testfix.WriteFile(docs, "a.md", "# A\n\nplain note\n")
	h.run("kb", "add", docs)
	h.run("kb", "sync")
	out := h.run("kb", "search", "secret notes", "--json")
	if strings.Contains(out, ".claude") {
		t.Errorf("~/.claude content was indexed:\n%s", out)
	}

	ssh := filepath.Join(h.dir, ".ssh")
	os.MkdirAll(ssh, 0o700)
	if _, _, err := h.runRaw(h.bin, "kb", "add", ssh, "--chat"); err == nil {
		t.Error("~/.ssh was accepted as a chat source")
	}
}

// ---------------------------------------------------------------------------
// AC-38: a knowledge base written by the v2 binary opens, searches without a
// re-index, and keeps its documents as kind "document".
// ---------------------------------------------------------------------------

func TestSystem_AC38_UpgradeFromV2(t *testing.T) {
	bin := conduitBin(t)
	v2 := os.Getenv("CONDUIT_V2_BIN")
	if v2 == "" {
		t.Skip("set CONDUIT_V2_BIN to a v2 build to run the upgrade test")
	}
	h := newHome(t, bin, "")
	docs := filepath.Join(h.dir, "docs")
	for name, body := range testfix.SmallDocs {
		testfix.WriteFile(docs, name, body)
	}
	if out, errOut, err := h.runRaw(v2, "kb", "add", docs, "--name", "docs"); err != nil {
		t.Fatalf("v2 kb add: %v\n%s%s", err, out, errOut)
	}
	if out, errOut, err := h.runRaw(v2, "kb", "sync"); err != nil {
		t.Fatalf("v2 kb sync: %v\n%s%s", err, out, errOut)
	}
	v2Search, _, _ := h.runRaw(v2, "kb", "search", "billing on-call", "--json")

	// Phase 1 binary on the same file: search first, before any sync.
	out := h.run("kb", "search", "billing on-call", "--json")
	if !strings.Contains(out, "runbook.md") {
		t.Errorf("search on the upgraded knowledge base found nothing:\n%s", out)
	}
	if !strings.Contains(v2Search, "runbook.md") {
		t.Errorf("v2 itself did not find the document (fixture problem):\n%s", v2Search)
	}
	list := h.run("kb", "list", "--json")
	if !strings.Contains(list, `"profile":"documents"`) {
		t.Errorf("old source has no documents profile:\n%s", list)
	}
	// A sync after the upgrade re-reads files once (new modified-time format)
	// but changes nothing.
	syncOut := h.run("kb", "sync")
	if !strings.Contains(syncOut, "0 added, 0 updated, 0 deleted") {
		t.Errorf("first phase 1 sync over a v2 knowledge base changed documents:\n%s", syncOut)
	}
}

// ---------------------------------------------------------------------------
// AC-13 .. AC-15 over the protocol, with the real embedding model
// ---------------------------------------------------------------------------

func TestSystem_Q7OverMCPWithModel(t *testing.T) {
	bin := conduitBin(t)
	model := os.Getenv("CONDUIT_IT_MODEL")
	if model == "" {
		t.Skip("set CONDUIT_IT_MODEL to run the real-model system checks")
	}
	cfg := fmt.Sprintf("embed:\n  provider: llama-server\n  llama_server:\n    model_path: %s\n    idle_timeout: 1m\ntelemetry:\n  local_query_log: false\n", model)
	h := newHome(t, bin, cfg)
	h.seed()
	cs, cmd := h.mcpClientCmd()
	defer func() {
		if cmd.Process != nil {
			t.Logf("conduit mcp kb process RSS after the Q7 run: %.1f MB", rssMB(cmd.Process.Pid))
		}
	}()
	for _, q := range testfix.Q7 {
		search, _ := call(t, cs, "kb_search", map[string]any{"query": q.Query})
		hits := strings.Split(search, "\n**")
		top3 := strings.Join(hits[:min(3, len(hits))], "\n")
		if !strings.Contains(top3, q.Answer) {
			t.Errorf("AC-13 %s over MCP: answer not in the top 3", q.ID)
		}
		ctxOut, _ := call(t, cs, "kb_search_with_context", map[string]any{"query": q.Query})
		if !strings.Contains(ctxOut, q.Answer) {
			t.Errorf("AC-14 %s over MCP: answer not in the response", q.ID)
		}
		recall, _ := call(t, cs, "kb_recall", map[string]any{"query": q.Query})
		rhits := strings.Split(recall, "\n**")
		rtop3 := strings.Join(rhits[:min(3, len(rhits))], "\n")
		if !strings.Contains(rtop3, q.Answer) {
			t.Errorf("AC-15 %s over MCP: answer not in the recall top 3", q.ID)
		}
	}
}
