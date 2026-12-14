package kb

// Phase 1: the chat reader against REAL Claude Code session files. Opt-in:
// set CONDUIT_REAL_CHAT_DIR to a folder of copied .jsonl session files. The
// files are never committed; this test reads them and checks invariants only.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestRealClaudeCodeSessions(t *testing.T) {
	dir := os.Getenv("CONDUIT_REAL_CHAT_DIR")
	if dir == "" {
		t.Skip("set CONDUIT_REAL_CHAT_DIR to a folder of real Claude Code .jsonl files")
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if len(files) == 0 {
		t.Skip("no .jsonl files")
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		conv, err := ReadChatFile(f, data, DefaultChatReadOptions())
		if err != nil {
			t.Fatalf("%s: %v", filepath.Base(f), err)
		}
		if conv.Origin != "claude-code" || len(conv.Turns) == 0 {
			t.Fatalf("%s: origin %q, %d turns", filepath.Base(f), conv.Origin, len(conv.Turns))
		}

		// Expected counts straight from the file: every user/assistant line
		// with real (non-meta) content must land in some turn.
		var thinking []string
		var userTexts, toolResults, toolUses int
		sc := bufio.NewScanner(bytes.NewReader(data))
		sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
		for sc.Scan() {
			var l struct {
				Type    string `json:"type"`
				IsMeta  bool   `json:"isMeta"`
				Message struct {
					Content json.RawMessage `json:"content"`
				} `json:"message"`
			}
			if json.Unmarshal(sc.Bytes(), &l) != nil || (l.Type != "user" && l.Type != "assistant") || l.IsMeta {
				continue
			}
			var s string
			if json.Unmarshal(l.Message.Content, &s) == nil {
				if strings.TrimSpace(s) != "" {
					userTexts++
				}
				continue
			}
			var blocks []struct {
				Type     string `json:"type"`
				Thinking string `json:"thinking"`
			}
			json.Unmarshal(l.Message.Content, &blocks)
			for _, b := range blocks {
				switch b.Type {
				case "thinking":
					if len(b.Thinking) > 40 {
						thinking = append(thinking, b.Thinking[:40])
					}
				case "tool_result":
					toolResults++
				case "tool_use":
					toolUses++
				}
			}
		}

		transcript := RenderTranscript(conv)
		for _, th := range thinking {
			if strings.Contains(transcript, th) {
				t.Errorf("%s: reasoning text leaked into the transcript", filepath.Base(f))
				break
			}
		}
		if got := strings.Count(transcript, "→ tool "); got != toolUses {
			t.Errorf("%s: %d tool calls in transcript, %d in file", filepath.Base(f), got, toolUses)
		}
		chunks := PackTurns("doc_real", conv, 1000)
		for _, c := range chunks {
			if utf8.RuneCountInString(c.Content) > 1000 {
				t.Errorf("%s: passage %d has %d characters", filepath.Base(f), c.Index, utf8.RuneCountInString(c.Content))
			}
		}
		if JoinPassages(chunks) != transcript {
			t.Errorf("%s: passages do not rebuild the transcript", filepath.Base(f))
		}
		t.Logf("%s: %d bytes, %d turns, %d passages, %d tool calls, %d tool results, %d plain user messages, %d reasoning blocks dropped, %d skipped lines",
			filepath.Base(f), len(data), len(conv.Turns), len(chunks), toolUses, toolResults, userTexts, len(thinking), conv.SkippedLines)
	}
}
