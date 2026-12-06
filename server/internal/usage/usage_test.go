package usage

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func asst(ts time.Time, id, model, cwd string, in, out, cr, cw int64) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"requestId":"req_%s","cwd":%q,"message":{"id":"msg_%s","model":%q,"usage":{"input_tokens":%d,"output_tokens":%d,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d}}}`+"\n",
		ts.UTC().Format(time.RFC3339Nano), id, cwd, id, model, in, out, cr, cw)
}

func write(t *testing.T, path, s string, appendTo bool) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o700)
	flag := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if appendTo {
		flag = os.O_CREATE | os.O_WRONLY | os.O_APPEND
	}
	f, err := os.OpenFile(path, flag, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(s)
	f.Close()
}

func TestReport(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 11, 22, 15, 0, 0, 0, time.Local)
	yesterday := now.AddDate(0, 0, -1)
	old := now.AddDate(0, 0, -30)
	s := New(root)
	s.Now = func() time.Time { return now }
	s.MinEvery = 0

	main := filepath.Join(root, "-p1", "s1.jsonl")
	write(t, main,
		`{"type":"user","message":{"content":"hi"}}`+"\n"+
			asst(now, "a", "claude-opus-5-5", "/p1", 10, 100, 1000, 50)+
			asst(now, "a", "claude-opus-5-5", "/p1", 10, 100, 1000, 50)+ // same response, 2nd content block
			asst(now, "b", "claude-haiku-5-5", "/p1", 1, 2, 3, 4)+
			asst(yesterday, "c", "claude-opus-5-5", "/p1", 7, 7, 7, 7)+
			asst(old, "d", "claude-opus-5-5", "/p1", 999, 999, 999, 999)+
			`{"type":"assistant","timestamp":"`+now.UTC().Format(time.RFC3339)+`","message":{"id":"msg_e","model":"<synthetic>","usage":{"input_tokens":0,"output_tokens":0}}}`+"\n", false)
	write(t, filepath.Join(root, "-p2", "s2", "subagents", "agent-1.jsonl"),
		asst(now, "s", "claude-haiku-5-5", "/p2", 5, 5, 5, 5), false)

	r := s.Report()
	want := Counts{Input: 16, Output: 107, CacheRead: 1008, CacheWrite: 59, Messages: 3}
	if r.Today != want {
		t.Fatalf("today %+v, want %+v", r.Today, want)
	}
	if r.TodaySub != (Counts{5, 5, 5, 5, 1}) {
		t.Fatalf("sub %+v", r.TodaySub)
	}
	if len(r.Days) != 7 || r.Days[6].Day != "2026-11-22" || r.Days[5].Input != 7 || r.Days[0].Day != "2026-11-16" {
		t.Fatalf("days %+v", r.Days)
	}
	if len(r.Models) != 2 || r.Models[0].Name != "claude-opus-5-5" || r.Models[0].Messages != 1 {
		t.Fatalf("models %+v", r.Models)
	}
	if len(r.Projects) != 2 || r.Projects[0].Name != "/p1" || r.Projects[1].Name != "/p2" {
		t.Fatalf("projects %+v", r.Projects)
	}

	// incremental: a partial line is not counted until it is complete
	line := asst(now, "f", "claude-opus-5-5", "/p1", 1, 1, 1, 1)
	write(t, main, line[:40], true)
	if r := s.Report(); r.Today.Messages != 3 {
		t.Fatalf("partial line counted: %+v", r.Today)
	}
	write(t, main, line[40:], true)
	if r := s.Report(); r.Today.Messages != 4 || r.Today.Input != 17 {
		t.Fatalf("appended line not counted once: %+v", r.Today)
	}
	if r := s.Report(); r.Today.Messages != 4 {
		t.Fatalf("rescan double counted: %+v", r.Today)
	}
}

func TestSkipsHugeLinesAndKeepsGoing(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	s := New(root)
	huge := `{"type":"user","message":{"content":"` + strings.Repeat("x", maxLine+10) + `"}}` + "\n"
	write(t, filepath.Join(root, "p", "s.jsonl"), huge+asst(now, "a", "m", "/p", 1, 2, 3, 4), false)
	if r := s.Report(); r.Today.Messages != 1 || r.Today.Output != 2 {
		t.Fatalf("got %+v", r.Today)
	}
}

func TestDayRollover(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 11, 22, 23, 0, 0, 0, time.Local)
	s := New(root)
	s.MinEvery = 0
	s.Now = func() time.Time { return now }
	write(t, filepath.Join(root, "p", "s.jsonl"), asst(now, "a", "m", "/p", 1, 1, 1, 1), false)
	if r := s.Report(); r.Today.Messages != 1 {
		t.Fatal(r.Today)
	}
	now = now.Add(2 * time.Hour) // next day
	r := s.Report()
	if r.Today.Messages != 0 || r.Days[5].Messages != 1 || len(r.Models) != 0 {
		t.Fatalf("after midnight: %+v", r)
	}
}

func TestMissingRoot(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "nope"))
	if r := s.Report(); r.Today.Messages != 0 || len(r.Days) != 7 {
		t.Fatalf("%+v", r)
	}
}

func TestLongLineHalfWrittenIsCountedOnceComplete(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	s := New(root)
	s.MinEvery = 0
	path := filepath.Join(root, "p", "s.jsonl")
	// a >64KB assistant record (e.g. a big Write) caught while being appended
	line := asst(now, "big", "m", "/p", 1, 7, 0, 0)
	line = strings.Replace(line, `"usage"`, `"pad":"`+strings.Repeat("y", 200<<10)+`","usage"`, 1)
	write(t, path, line[:150<<10], false)
	if r := s.Report(); r.Today.Messages != 0 {
		t.Fatalf("partial line counted: %+v", r.Today)
	}
	write(t, path, line[150<<10:], true)
	if r := s.Report(); r.Today.Messages != 1 || r.Today.Output != 7 {
		t.Fatalf("completed line not counted: %+v", r.Today)
	}
}

func TestCostWeights(t *testing.T) {
	c := Counts{Input: 100, Output: 10, CacheRead: 1000, CacheWrite: 40}
	// 100 + 1.25*30 + 2*10 + 0.1*1000 + 5*10
	if got := cost("claude-haiku-4-5", c, 10); got != 100+37.5+20+100+50 {
		t.Fatalf("cost %v", got)
	}
	if got := cost("claude-opus-5-5", Counts{CacheRead: 1000}, 0); got != 50 {
		t.Fatalf("opus 5.5 cache read %v", got)
	}
	if got := cost("claude-fable-5-2", Counts{CacheRead: 1000}, 0); got != 25 {
		t.Fatalf("fable 5.2 cache read %v", got)
	}
	if got := cost("x", Counts{CacheWrite: 8}, 99); got != 16 { // 1h part capped at the writes
		t.Fatalf("1h cap %v", got)
	}
}

func TestConversationsRankedByCost(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 11, 22, 15, 0, 0, 0, time.Local)
	s := New(root)
	s.Now = func() time.Time { return now }
	s.MinEvery = 0
	// "reader" re-reads a huge context: most raw tokens, but cache reads are cheap
	write(t, filepath.Join(root, "-p1", "reader.jsonl"),
		`{"type":"ai-title","aiTitle":"读很多"}`+"\n"+
			asst(now, "r1", "claude-opus-5-5", "/p1", 0, 100, 900_000, 0)+
			asst(now, "r2", "claude-opus-5-5", "/p1", 0, 100, 900_000, 0), false)
	// "writer" has fewer raw tokens but writes output and cache
	write(t, filepath.Join(root, "-p2", "writer.jsonl"),
		`{"type":"ai-title","aiTitle":"旧标题"}`+"\n"+
			`{"type":"custom-title","customTitle":"我起的名字","sessionId":"writer"}`+"\n"+
			`{"type":"ai-title","aiTitle":"更新的 AI 标题"}`+"\n"+
			asst(now, "w1", "claude-haiku-5-5", "/p2", 1000, 20_000, 0, 50_000), false)
	// its subagent counts towards it (the main model still costs more)
	write(t, filepath.Join(root, "-p2", "writer", "subagents", "agent-1.jsonl"),
		`{"type":"ai-title","aiTitle":"子代理不是对话标题"}`+"\n"+
			asst(now, "w2", "claude-sonnet-4-6", "/p2/sub", 0, 30_000, 0, 0), false)
	// yesterday's conversation is not today's
	write(t, filepath.Join(root, "-p3", "old.jsonl"), asst(now.AddDate(0, 0, -1), "o1", "claude-opus-5-5", "/p3", 0, 999_999, 0, 0), false)

	r := s.Report()
	if len(r.Convs) != 2 {
		t.Fatalf("convs %+v", r.Convs)
	}
	w, rd := r.Convs[0], r.Convs[1]
	// writer: 1000 + 1.25*50000 + 5*50000 = 313500; reader: 0.05*1.8M + 5*200 = 91000
	if w.ID != "writer" || w.Cost != 313_500 || rd.ID != "reader" || rd.Cost != 91_000 {
		t.Fatalf("order/cost %+v", r.Convs)
	}
	if rd.Input+rd.CacheRead+rd.Output <= w.Input+w.CacheWrite+w.Output {
		t.Fatal("test premise: the reader has more raw tokens")
	}
	if w.Title != "我起的名字" || rd.Title != "读很多" {
		t.Fatalf("titles %q %q", w.Title, rd.Title)
	}
	if w.Project != "/p2" || w.Model != "claude-haiku-5-5" || w.Output != 50_000 || w.Messages != 2 {
		t.Fatalf("writer %+v", w)
	}
	if r.TodayCost != 404_500 || w.Share < 0.775 || w.Share > 0.776 {
		t.Fatalf("total %v share %v", r.TodayCost, w.Share)
	}

	// more than TopConvs: only the top ones, the rest still in the total
	for i := 0; i < TopConvs+3; i++ {
		write(t, filepath.Join(root, "-p4", fmt.Sprintf("c%02d.jsonl", i)), asst(now, fmt.Sprintf("c%d", i), "m", "/p4", int64(i+1), 0, 0, 0), false)
	}
	r = s.Report()
	if len(r.Convs) != TopConvs || r.Convs[0].ID != "writer" {
		t.Fatalf("top %d: %+v", len(r.Convs), r.Convs[0])
	}
	if r.TodayCost != 404_500+66 {
		t.Fatalf("total %v", r.TodayCost)
	}
}
