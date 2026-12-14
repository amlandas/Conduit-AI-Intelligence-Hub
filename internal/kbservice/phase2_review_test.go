package kbservice

// Regression tests for the findings of the phase 2 review passes (iteration
// 1). Each names the finding it guards.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// R1: Record and flush racing with close must not panic (send on a closed
// channel). Seen when `conduit mcp kb` shuts down with calls in flight.
func TestReview_CloseRaceDoesNotPanic(t *testing.T) {
	for round := 0; round < 30; round++ {
		cfg := testConfig(t)
		svc, err := Open(cfg)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		stop := make(chan struct{})
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("panic: %v", r)
					}
				}()
				for {
					select {
					case <-stop:
						return
					default:
					}
					h := &Handover{Tool: "kb_search", Query: "x", Passages: []Passage{{ID: "chunk_1", Text: "t"}}}
					svc.Deliver(ctxFor("c"), h)
					svc.FlushLineage()
				}
			}()
		}
		time.Sleep(2 * time.Millisecond)
		svc.Close()
		close(stop)
		wg.Wait()
	}
}

// R2: removing a source purges every text logged against its documents:
// answer-check quotes, and entries written late (queued in another process).
func TestReview_RemoveSourcePurgesQuotesAndLateWrites(t *testing.T) {
	e := newPhase1Env(t)
	ctx := ctxFor("c")
	h, err := e.svc.Recall(ctx, RecallRequest{Query: "staging proxy port"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.CheckAnswer(ctx, CheckRequest{Answer: "We decided the staging proxy listens on port 7443, not 8443.", ConnectionID: "c", HandoverID: h.ID}); err != nil {
		t.Fatal(err)
	}
	// A second process whose writer is held: its entry is still queued when
	// the source goes.
	other, err := OpenWith(e.cfg, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	other.lin.testHold = make(chan struct{})
	if _, err := other.Recall(ctxFor("o"), RecallRequest{Query: "who owns the staging proxy"}); err != nil {
		t.Fatal(err)
	}
	srcs, _ := e.svc.ListSources(context.Background())
	for _, s := range srcs.Sources {
		if s.Profile == "chat" {
			if _, err := e.svc.RemoveSource(context.Background(), s.SourceID); err != nil {
				t.Fatal(err)
			}
		}
	}
	close(other.lin.testHold)
	other.FlushLineage()
	other.Close()
	var n int
	e.svc.DB().QueryRow(`SELECT COUNT(*) FROM kb_handover_text t WHERE EXISTS (SELECT 1 FROM kb_handover_items i WHERE i.text_hash = t.text_hash AND i.path LIKE ?)`, "%team-thread%").Scan(&n)
	if n != 0 {
		t.Errorf("%d texts of the removed chat source survived (quotes or late writes)", n)
	}
	if rep, _ := e.svc.LineageVerify(context.Background()); !rep.OK {
		t.Errorf("verify after purge: %+v", rep)
	}
}

// R3: verify never reports a false break while another process writes.
func TestReview_VerifyUnderConcurrentWrites(t *testing.T) {
	e := newPhase1Env(t)
	other, err := OpenWith(e.cfg, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		// Bounded: an endless writer grows the log without limit, and every
		// verify scans all of it, which under -race took minutes.
		for i := 0; i < 3000; i++ {
			select {
			case <-stop:
				return
			default:
			}
			other.Deliver(ctxFor("o"), &Handover{Tool: "kb_search", Query: fmt.Sprint(i), Passages: []Passage{{ID: "chunk_x", Text: fmt.Sprint(i)}}})
		}
	}()
	for i := 0; i < 40; i++ {
		rep, err := e.svc.LineageVerify(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !rep.OK {
			t.Errorf("false break while another process writes: %+v", rep)
			break
		}
	}
	close(stop)
	wg.Wait()
}

// R4: a quote window never slices through a rune when lower-casing changes
// byte lengths.
func TestReview_QuoteWindowRuneSafe(t *testing.T) {
	u := &unit{text: "ȺȺȺȺȺȺ the proxy listens on port 42 for staging traffic", ids: []string{"chunk_a"}}
	u.prepare()
	a := analyse("The staging proxy listens on port 42.", true)
	q := u.quoteAround(a)
	if !strings.Contains(q, "42") {
		t.Errorf("quote %q", q)
	}
}

// R5: a 12,000-character answer against 135 passages is checked quickly.
func TestReview_AnswerCheckSpeed(t *testing.T) {
	var units []*unit
	for i := 0; i < 135; i++ {
		u := &unit{ids: []string{fmt.Sprintf("chunk_%d", i)}, text: strings.Repeat(fmt.Sprintf("The service_%d listens on port %d and is owned by Priya since 2026-03-0%d. ", i, 7000+i, i%9+1), 8)}
		u.prepare()
		units = append(units, u)
	}
	var sb strings.Builder
	for sb.Len() < 12000 {
		fmt.Fprintf(&sb, "The service_%d listens on port %d and is owned by Marco. ", sb.Len()%135, 8000+sb.Len()%97)
	}
	start := time.Now()
	for _, sent := range splitAnswer(sb.String()) {
		a := analyse(sent.Text, true)
		for _, u := range units {
			u.clashes(a)
			u.quotes(a)
			u.factsMatch(a)
		}
	}
	if d := time.Since(start); d > 1500*time.Millisecond {
		t.Errorf("checking took %v", d)
	}
}

// R9: a number must keep its unit word: "30 days" is not "30 minutes".
func TestReview_NumberKeepsItsUnit(t *testing.T) {
	u := &unit{text: "Staging logs are kept for 90 days. Staging backups run every 30 minutes."}
	u.prepare()
	if u.factsMatch(analyse("The retention period for staging logs is 30 days.", true)) {
		t.Error("30 days matched 30 minutes")
	}
	if !u.factsMatch(analyse("Staging backups run every 30 minutes.", true)) {
		t.Error("the true sentence no longer matches")
	}
}

// R8: last above 50 pages instead of stopping at 50.
func TestReview_SourcesUsedLastPages(t *testing.T) {
	e := newPhase1Env(t)
	for i := 0; i < 70; i++ {
		e.svc.Deliver(ctxFor("p"), &Handover{Tool: "kb_search", Query: fmt.Sprint(i), Passages: []Passage{{ID: "chunk_p", Text: "t"}}})
	}
	r1, err := e.svc.SourcesUsed(context.Background(), SourcesUsedRequest{ConnectionID: "p", Last: 60})
	if err != nil {
		t.Fatal(err)
	}
	if len(r1.Handovers) != 50 || r1.NextPage == "" {
		t.Fatalf("first page %d, next %q", len(r1.Handovers), r1.NextPage)
	}
	r2, err := e.svc.SourcesUsed(context.Background(), SourcesUsedRequest{ConnectionID: "p", Last: 60, Page: r1.NextPage})
	if err != nil {
		t.Fatal(err)
	}
	if len(r2.Handovers) != 10 || r2.NextPage != "" {
		t.Errorf("second page %d, next %q", len(r2.Handovers), r2.NextPage)
	}
}

// R14: seq keeps growing after a prune removes every entry.
func TestReview_SeqContinuesAfterFullPrune(t *testing.T) {
	e := newPhase1Env(t)
	e.svc.Deliver(ctxFor("s"), &Handover{Tool: "kb_search", Query: "a", Passages: []Passage{{ID: "chunk_s", Text: "t"}}})
	first := lastRecord(t, e.svc).Seq
	if _, err := e.svc.LineagePrune(context.Background(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	e.svc.Deliver(ctxFor("s"), &Handover{Tool: "kb_search", Query: "b", Passages: []Passage{{ID: "chunk_s", Text: "t"}}})
	if next := lastRecord(t, e.svc).Seq; next <= first {
		t.Errorf("seq restarted: %d after %d", next, first)
	}
	if rep, _ := e.svc.LineageVerify(context.Background()); !rep.OK {
		t.Errorf("verify after a full prune: %+v", rep)
	}
}

// dropFirst is a policy filter that withholds the first passage of audit
// handovers, as a phase 3 rule might.
type dropFirst struct{}

func (dropFirst) Apply(_ context.Context, h *Handover) error {
	if h.Kind == KindAudit && len(h.Passages) > 1 {
		h.Withheld = append(h.Withheld, h.Passages[0])
		h.Passages = h.Passages[1:]
	}
	return nil
}

// R12: audit quotes return to their own sentence by tag; a withheld quote is
// cleared, never shown unfiltered.
func TestReview_AuditQuotesMappedByTag(t *testing.T) {
	e := newPhase1Env(t)
	ctx := ctxFor("q")
	h, _ := e.svc.Recall(ctx, RecallRequest{Query: "staging proxy port owner"})
	e.svc.SetPolicyFilter(dropFirst{})
	answer := "We decided the staging proxy listens on port 7443, not 8443. The staging proxy owner is Priya, revisit after the March VPN upgrade."
	rep, err := e.svc.CheckAnswer(ctx, CheckRequest{Answer: answer, ConnectionID: "q", HandoverID: h.ID})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Sentences[0].Quote != "" {
		t.Errorf("withheld quote still shown: %q", rep.Sentences[0].Quote)
	}
	if len(rep.Sentences) > 1 && rep.Sentences[1].Verdict != VerdictNotFound && !strings.Contains(rep.Sentences[1].Quote, "Priya") {
		t.Errorf("second sentence got the wrong quote: %q", rep.Sentences[1].Quote)
	}
}

// Hands-on run: a person's name in the answer "clashed" with the acronym VPN
// in a passage sentence. Acronyms are their own kind.
func TestReview_AcronymDoesNotClashWithName(t *testing.T) {
	u := &unit{text: "Update: after the March VPN upgrade the staging proxy moved from port 7443 to port 9443. Priya approved the change."}
	u.prepare()
	if u.clashes(analyse("The staging proxy is owned by Priya.", true)) {
		t.Error("Priya clashed with VPN")
	}
}
