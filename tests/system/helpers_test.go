package system

// Shared helpers for the system suite: build the binary, a fresh home folder,
// run the CLI, speak MCP to `conduit mcp kb`. Phases 1 and 2 use them; phases
// 3 and 4 will too.

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/simpleflo/conduit/internal/testfix"
)

var (
	buildOnce sync.Once
	binPath   string
	buildErr  error
)

// systemVersion is the version the suite stamps into the binary, so AC-50 can
// check that it reaches the MCP handshake and the lineage log.
const systemVersion = "2.1.0-test"

// conduitBin builds the binary under test once per test run.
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
		cmd := exec.Command("go", "build", "-tags", "fts5", "-ldflags", "-X main.Version="+systemVersion, "-o", binPath, "./cmd/conduit")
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

// env is the child's environment: the temp HOME, and no CONDUIT_* setting
// from the developer's shell. Config reads CONDUIT_* variables (for example
// CONDUIT_DATA_DIR), so passing them through would point the tests at the
// developer's real knowledge base. Only the suite's own switches pass.
func (h *home) env() []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "HOME=") {
			continue
		}
		if strings.HasPrefix(kv, "CONDUIT_") && !suiteSwitch(kv) {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "HOME="+h.dir)
}

func suiteSwitch(kv string) bool {
	for _, p := range []string{"CONDUIT_SYSTEM=", "CONDUIT_V2_BIN=", "CONDUIT_IT_MODEL=", "CONDUIT_IT_DOCS=", "CONDUIT_P1_BIN="} {
		if strings.HasPrefix(kv, p) {
			return true
		}
	}
	return false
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
	cmd.Dir = h.dir // a conduit.yaml in the working directory would win over HOME's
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
	return h.mcpClientAs("phase1-system", "0.0.1")
}

// mcpClientAs connects a client that names itself, as a real AI client does.
func (h *home) mcpClientAs(name, version string) (*mcp.ClientSession, *exec.Cmd) {
	h.t.Helper()
	cmd := exec.Command(h.bin, "mcp", "kb")
	cmd.Env = h.env()
	cmd.Dir = h.dir
	client := mcp.NewClient(&mcp.Implementation{Name: name, Version: version}, nil)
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

// dropStampLine removes the phase 2 stamp line from the start of a response.
func dropStampLine(out string) string {
	if strings.HasPrefix(out, "[conduit handover ") {
		if i := strings.IndexByte(out, '\n'); i >= 0 {
			return strings.TrimLeft(out[i+1:], "\n")
		}
	}
	return out
}
