package session

import (
	"bufio"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ddombrow/malachi/agent"
)

// tau_session.jsonl is written by tau's own entry_to_json_line.
func TestGoldenTauSessionRoundTrip(t *testing.T) {
	f, err := os.Open("testdata/tau_session.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var e Entry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatalf("decode %s: %v", sc.Bytes(), err)
		}
		out, _ := json.Marshal(&e)
		var want, got any
		_ = json.Unmarshal(sc.Bytes(), &want)
		_ = json.Unmarshal(out, &got)
		if !reflect.DeepEqual(want, got) {
			t.Errorf("mismatch\nwant %s\n got %s", sc.Bytes(), out)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestLoadAndReplayTauSession(t *testing.T) {
	f, err := Load("testdata/tau_session.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	// Tip skips the legacy leaf entry: e10 (branch summary off e3).
	if f.TipID() != "e10" {
		t.Fatalf("tip %s", f.TipID())
	}
	st := Replay(BranchPath(f.Entries(), "e9"))
	if st.Model != "kimi-k2.7-code" || st.Provider != "opencode-go" || st.ThinkingLevel != "medium" || st.Title != "demo" {
		t.Fatalf("state: %+v", st)
	}
	// Compaction at e9 keeps from e5: summary, toolResult(e5), custom message(e8).
	if len(st.Messages) != 3 || st.Messages[0].Role() != "compactionSummary" || st.Messages[1].Role() != "toolResult" || st.Messages[2].Role() != "custom" {
		roles := []string{}
		for _, m := range st.Messages {
			roles = append(roles, m.Role())
		}
		t.Fatalf("roles: %v", roles)
	}
	branch := Replay(BranchPath(f.Entries(), "e10"))
	if len(branch.Messages) != 2 || branch.Messages[1].Role() != "branchSummary" {
		t.Fatalf("branch: %d", len(branch.Messages))
	}
}

func TestFileLazyCreateAndAppendChain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s", "x.jsonl")
	f := NewFile(path)
	if f.Exists() {
		t.Fatal("created too early")
	}
	info := NewSessionInfo("/tmp", "")
	_ = f.Append(info)
	msg := NewMessageEntry(agent.NewUserText("hi"))
	_ = f.Append(msg)
	if msg.ParentID != info.ID {
		t.Fatal("append must parent on the tip")
	}
	g, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	st := Replay(BranchPath(g.Entries(), g.TipID()))
	if len(st.Messages) != 1 || agent.MessageText(st.Messages[0]) != "hi" || st.Cwd != "/tmp" {
		t.Fatalf("replay: %+v", st)
	}
	infos, _ := List(filepath.Dir(path))
	if len(infos) != 1 || infos[0].Preview != "hi" {
		t.Fatalf("list: %+v", infos)
	}
}

func TestReplayReportsEntryIDsPerMessage(t *testing.T) {
	f, err := Load("testdata/tau_session.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	st := Replay(BranchPath(f.Entries(), "e9"))
	if len(st.EntryIDs) != len(st.Messages) {
		t.Fatalf("%d ids for %d messages", len(st.EntryIDs), len(st.Messages))
	}
	// The compaction summary is synthesized; the rest came from entries.
	if want := []string{"", "e5", "e8"}; strings.Join(st.EntryIDs, ",") != strings.Join(want, ",") {
		t.Fatalf("entry ids = %v, want %v", st.EntryIDs, want)
	}
}

func TestLatestIsTheNewestSessionThatLoads(t *testing.T) {
	dir := t.TempDir()
	if _, err := Latest(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("empty directory: err = %v, want fs.ErrNotExist", err)
	}
	now := time.Now()
	write := func(name, body string, age time.Duration) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
		return p
	}
	entry := `{"id":"a","parent_id":null,"timestamp":1,"type":"session_info","cwd":"/x"}` + "\n"
	write("old.jsonl", entry, 3*time.Hour)
	newest := write("new.jsonl", entry, 2*time.Hour)
	write("broken.jsonl", "{not json\n", time.Hour)
	write("notes.txt", "not a session", 0)

	got, err := Latest(dir)
	if err != nil || got != newest {
		t.Fatalf("Latest = %q, %v; want %q (the newest that loads)", got, err, newest)
	}
	infos, err := List(dir)
	if err != nil || len(infos) == 0 || infos[0].Path != got {
		t.Fatalf("Latest must agree with List's first entry: %v, %v", infos, err)
	}
}

// writeSession appends two entries the way the agent does and returns the
// file's bytes.
func writeSession(t *testing.T, path string) []byte {
	t.Helper()
	f := NewFile(path)
	if err := f.Append(NewSessionInfo("/tmp", "")); err != nil {
		t.Fatal(err)
	}
	if err := f.Append(NewMessageEntry(agent.NewUserText("first"))); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// An Append cut short leaves part of a line with no newline. Load keeps every
// whole entry; the next Append sets the fragment aside and writes after the
// last whole entry, so the file is valid again.
func TestLoadRecoversFromATornLastEntry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.jsonl")
	whole := writeSession(t, path)
	fragment := `{"id":"zz","parent_id":"`
	if err := os.WriteFile(path, append(whole, fragment...), 0o600); err != nil {
		t.Fatal(err)
	}

	f, err := Load(path)
	if err != nil {
		t.Fatalf("a torn last entry should not stop the session loading: %v", err)
	}
	if n := len(f.Entries()); n != 2 {
		t.Fatalf("entries = %d, want the 2 whole ones", n)
	}
	size, savedAs := f.Torn()
	if size != len(fragment) || savedAs != path+".torn" {
		t.Fatalf("Torn() = %d, %q", size, savedAs)
	}
	if b, _ := os.ReadFile(path); len(b) != len(whole)+len(fragment) {
		t.Fatal("Load wrote to the file")
	}

	if err := f.Append(NewMessageEntry(agent.NewUserText("second"))); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path + ".torn"); string(b) != fragment+"\n" {
		t.Fatalf("set-aside fragment = %q", b)
	}
	g, err := Load(path)
	if err != nil {
		t.Fatalf("after the repair: %v", err)
	}
	if size, _ := g.Torn(); size != 0 {
		t.Fatal("still torn after the repair")
	}
	st := Replay(BranchPath(g.Entries(), g.TipID()))
	if len(st.Messages) != 2 || agent.MessageText(st.Messages[1]) != "second" {
		t.Fatalf("replay: %+v", st.Messages)
	}
}

// A bad line followed by more of the file is not an interrupted write.
func TestLoadRefusesACorruptEntryBeforeTheEnd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.jsonl")
	whole := writeSession(t, path)
	i := strings.IndexByte(string(whole), '\n')
	corrupt := string(whole[:i+1]) + "{not json\n" + string(whole[i+1:])
	if err := os.WriteFile(path, []byte(corrupt), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("want an error naming line 2, got %v", err)
	}
	// A whole last line that is bad, newline and all, is corruption too.
	if err := os.WriteFile(path, append(whole, "{not json\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("a complete but invalid last line loaded")
	}
}

// A whole last entry missing only its newline (written by something else) is
// kept, and the next Append starts a line of its own.
func TestAppendAfterAnUnterminatedLastEntry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.jsonl")
	whole := writeSession(t, path)
	if err := os.WriteFile(path, whole[:len(whole)-1], 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := Load(path)
	if err != nil || len(f.Entries()) != 2 {
		t.Fatalf("Load: %v, %d entries", err, len(f.Entries()))
	}
	if size, _ := f.Torn(); size != 0 {
		t.Fatal("a whole entry was reported torn")
	}
	if err := f.Append(NewMessageEntry(agent.NewUserText("second"))); err != nil {
		t.Fatal(err)
	}
	g, err := Load(path)
	if err != nil || len(g.Entries()) != 3 {
		t.Fatalf("after Append: %v", err)
	}
}

func TestGoalChangeReplayAndCompaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "goal.jsonl")
	f := NewFile(path)
	if err := f.Append(NewSessionInfo("/tmp", "")); err != nil {
		t.Fatal(err)
	}
	want := GoalRecord{
		Objective:   "make tests pass",
		Status:      "active",
		Cycles:      2,
		MaxCycles:   15,
		Reason:      "unit tests still failing",
		LastVerdict: "continue",
	}
	if err := f.Append(NewGoalChange(want)); err != nil {
		t.Fatal(err)
	}
	m1 := NewMessageEntry(agent.NewUserText("start"))
	m2 := NewMessageEntry(agent.NewUserText("kept"))
	if err := f.Append(m1); err != nil {
		t.Fatal(err)
	}
	if err := f.Append(m2); err != nil {
		t.Fatal(err)
	}
	if err := f.Append(NewCompactionEntry("summary", m2.ID, 1000, agent.Usage{}, "p", "m")); err != nil {
		t.Fatal(err)
	}
	g, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	st := Replay(BranchPath(g.Entries(), g.TipID()))
	if st.Goal == nil || *st.Goal != want {
		t.Fatalf("goal after compaction = %+v, want %+v", st.Goal, want)
	}
	if err := g.Append(NewGoalChange(GoalRecord{})); err != nil {
		t.Fatal(err)
	}
	g2, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	st2 := Replay(BranchPath(g2.Entries(), g2.TipID()))
	if st2.Goal != nil {
		t.Fatalf("cleared goal = %+v, want nil", st2.Goal)
	}
}

func TestUnmarshalRejectsCorruptJSON(t *testing.T) {
	cases := []string{
		`{"id":"1","type":"custom","timestamp":1,"data":{bad json}}`,
		`{"id":"1","type":"custom","timestamp":1,"data":notjson}`,
		`{"id":"1","type":"custom","timestamp":NaN}`,
		`{"id":"1","type":"custom","timestamp":+1}`,
		`{"id":"1","type":"custom","timestamp":01}`,
		`{"id":"1","type":"custom","timestamp":1,"message":{bad}}`,
		`{"id":"1","type":"message","timestamp":1,"message":{bad},"message":{"role":"user","content":"hi","timestamp":1}}`,
	}
	for _, line := range cases {
		var e Entry
		if err := e.UnmarshalJSON([]byte(line)); err == nil {
			t.Errorf("UnmarshalJSON(%s) = nil, want error", line)
		}
	}

	// Verify Load also rejects a corrupt middle line.
	p := filepath.Join(t.TempDir(), "corrupt.jsonl")
	good := `{"id":"1","type":"custom","timestamp":1,"data":{"ok":true}}`
	bad := `{"id":"2","parent_id":"1","type":"custom","timestamp":2,"data":{bad json}}`
	content := good + "\n" + bad + "\n" + good + "\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err == nil {
		t.Fatal("Load accepted corrupt middle line")
	}
}

func TestAppendRecreatesDeletedDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions")
	path := filepath.Join(dir, "s.jsonl")
	f := NewFile(path)
	if err := f.Append(NewMessageEntry(&agent.UserMessage{Content: agent.UserContent{Text: "first"}})); err != nil {
		t.Fatalf("first append: %v", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := f.Append(NewMessageEntry(&agent.UserMessage{Content: agent.UserContent{Text: "second"}})); err != nil {
		t.Fatalf("append after dir removed: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("session file missing after recreate: %v", err)
	}
}

func TestTimestampFormatMatchesEncodingJSON(t *testing.T) {
	vals := []float64{0, 1, -1.5, 1766700000, 1766700000.123, 1766700000.123456, 1e-7, 1e-6, 1e20, 1e21, 1e22}
	for _, v := range vals {
		e := &Entry{ID: "1", Type: TypeCustom, Timestamp: v}
		got, err := e.MarshalJSON()
		if err != nil {
			t.Fatalf("MarshalJSON(%v): %v", v, err)
		}
		wantNum, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		wantSub := `"timestamp":` + string(wantNum)
		if !strings.Contains(string(got), wantSub) {
			t.Errorf("MarshalJSON(%v) = %s, want %s", v, got, wantSub)
		}
	}
}

// TestEntryJSONCoversEveryStructField guards Entry's hand-written MarshalJSON
// and UnmarshalJSON against silently dropping newly added struct fields.
func TestEntryJSONCoversEveryStructField(t *testing.T) {
	wantFields := []string{"ID", "ParentID", "Timestamp", "Type", "Message", "Fields"}
	typ := reflect.TypeOf(Entry{})
	var gotFields []string
	for i := range typ.NumField() {
		f := typ.Field(i)
		if f.IsExported() {
			gotFields = append(gotFields, f.Name)
		}
	}
	if !reflect.DeepEqual(gotFields, wantFields) {
		t.Fatalf("Entry struct fields changed (%v vs %v): update Entry.MarshalJSON/UnmarshalJSON and this test", gotFields, wantFields)
	}
	e := &Entry{
		ID:        "id-1",
		ParentID:  "parent-1",
		Timestamp: 1766700000.25,
		Type:      TypeMessage,
		Message:   &agent.UserMessage{Content: agent.UserContent{Text: "hi"}, Timestamp: 123},
		Fields:    map[string]json.RawMessage{"extra": json.RawMessage(`{"k":1}`)},
	}
	raw, err := e.MarshalJSON()
	if err != nil {
		t.Fatalf("MarshalJSON: %v", err)
	}
	var got Entry
	if err := got.UnmarshalJSON(raw); err != nil {
		t.Fatalf("UnmarshalJSON: %v", err)
	}
	if !reflect.DeepEqual(&got, e) {
		t.Fatalf("Entry round-trip mismatch:\ngot:  %#v\nwant: %#v", &got, e)
	}
}
