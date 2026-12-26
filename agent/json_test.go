package agent

import (
	"bufio"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

func readLines(t *testing.T, path string) [][]byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var lines [][]byte
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		if len(sc.Bytes()) > 0 {
			lines = append(lines, append([]byte(nil), sc.Bytes()...))
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return lines
}

// assertSameJSON compares two JSON documents structurally (key order and
// float formatting like 0.0 vs 0 are ignored).
func assertSameJSON(t *testing.T, want, got []byte) {
	t.Helper()
	var w, g any
	if err := json.Unmarshal(want, &w); err != nil {
		t.Fatalf("want: %v", err)
	}
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("got: %v", err)
	}
	if !reflect.DeepEqual(w, g) {
		t.Errorf("JSON mismatch\nwant: %s\n got: %s", want, got)
	}
}

// Fixtures are generated from tau's pydantic models; round-tripping them
// proves malachi speaks the same Pi-compatible wire format.
func TestGoldenMessagesRoundTrip(t *testing.T) {
	for _, line := range readLines(t, "testdata/messages.jsonl") {
		m, err := DecodeMessage(line)
		if err != nil {
			t.Fatalf("decode %s: %v", line, err)
		}
		out, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		assertSameJSON(t, line, out)
	}
}

func TestUserContentForms(t *testing.T) {
	b, _ := json.Marshal(NewUserText("hi"))
	m, err := DecodeMessage(b)
	if err != nil {
		t.Fatal(err)
	}
	u := m.(*UserMessage)
	if u.Content.Blocks != nil || u.Content.Text != "hi" {
		t.Fatalf("string form not preserved: %+v", u.Content)
	}
}

func TestNilSlicesMarshalAsEmpty(t *testing.T) {
	b, _ := json.Marshal(&ToolResultMessage{ToolCallID: "c", ToolName: "x"})
	assertSameJSON(t, []byte(`{"role":"toolResult","toolCallId":"c","toolName":"x","content":[],"isError":false,"timestamp":0}`), b)
	b, _ = json.Marshal(&ToolCall{ID: "c", Name: "n"})
	assertSameJSON(t, []byte(`{"type":"toolCall","id":"c","name":"n","arguments":{}}`), b)
}

func TestGoldenAssistantEventsRoundTrip(t *testing.T) {
	for _, line := range readLines(t, "testdata/provider_events.jsonl") {
		e, err := DecodeAssistantEvent(line)
		if err != nil {
			t.Fatalf("decode %s: %v", line, err)
		}
		out, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		assertSameJSON(t, line, out)
	}
}

func TestGoldenAgentEventsRoundTrip(t *testing.T) {
	for _, line := range readLines(t, "testdata/events.jsonl") {
		e, err := DecodeEvent(line)
		if err != nil {
			t.Fatalf("decode %s: %v", line, err)
		}
		out, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		assertSameJSON(t, line, out)
	}
}

func TestDecodeMessagesStrictAndRoundTrip(t *testing.T) {
	// Corrupt JSON must always fail (never accepted by fast path).
	bad := []string{
		`{"role":"user","content":"hi","timestamp":01}`,
		`{"role":"user","content":"hi","timestamp":1.5}`,
		`{"role":"user","content":"unterminated}`,
		"{\"role\":\"user\",\"content\":\"bad\x01ctrl\",\"timestamp\":1}",
		`{"role":"user","content":"bad\xescape","timestamp\":1}`,
		`{"role":"user","content":"hi","timestamp":1} trailing`,
		`{"role":"assistant","content":[{"type":"text","text":"a",}],"api":"x","provider":"p","model":"m","usage":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"totalTokens":0,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}},"stopReason":"stop","timestamp":1}`,
		`{"role":"toolResult","toolCallId":"1","toolName":"r","content":[{"type":"text","text":"ok"}],"isError":tru,"timestamp":1}`,
	}
	for _, s := range bad {
		if _, err := DecodeMessage([]byte(s)); err == nil {
			t.Errorf("DecodeMessage(%s) = nil, want error", s)
		}
		if _, err := DecodeMessages([]byte("[" + s + "]")); err == nil {
			t.Errorf("DecodeMessages([%s]) = nil, want error", s)
		}
	}

	// Edge-case valid JSON that exercises unicode escapes, fallback keys,
	// out-of-order keys, nested arguments, and optional fields must round-trip.
	valid := []string{
		`{"timestamp":42,"content":"reordered","role":"user"}`,
		`{"role":"user","content":"unicode \u00e9 \uD83D\uDE00 and \"quotes\"\t\n\\","timestamp":1}`,
		`{"role":"assistant","content":[{"type":"toolCall","id":"c1","name":"t","arguments":{"nested":{"a":[1,2]},"x":"y"}},{"type":"thinking","thinking":"hmm","redacted":true}],"api":"a","provider":"p","model":"m","responseModel":"rm","usage":{"input":1,"output":2,"cacheRead":3,"cacheWrite":4,"cacheWrite1h":5,"reasoning":6,"totalTokens":10,"cost":{"input":0.001,"output":0.002,"cacheRead":0,"cacheWrite":0,"total":0.003}},"timing":{"totalDurationMs":99},"stopReason":"toolUse","timestamp":7}`,
		`{"role":"toolResult","toolCallId":"c1","toolName":"t","content":[{"type":"text","text":"line1\n\t\"line2\""}],"details":{"k":1},"isError":false,"timestamp":8}`,
	}
	for _, s := range valid {
		m, err := DecodeMessage([]byte(s))
		if err != nil {
			t.Fatalf("DecodeMessage(%s): %v", s, err)
		}
		out, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("Marshal(%T): %v", m, err)
		}
		m2, err := DecodeMessage(out)
		if err != nil {
			t.Fatalf("re-decode(%s): %v", out, err)
		}
		out2, err := json.Marshal(m2)
		if err != nil {
			t.Fatalf("re-marshal: %v", err)
		}
		assertSameJSON(t, out, out2)
	}
	arr := "[" + valid[0] + "," + valid[1] + "," + valid[2] + "," + valid[3] + "]"
	ms, err := DecodeMessages([]byte(arr))
	if err != nil || len(ms) != 4 {
		t.Fatalf("DecodeMessages(valid) = %d, %v", len(ms), err)
	}
}

// populateAllFields fills every exported field of a struct (recursively) with
// a distinct non-zero value so any field omitted by a hand-written JSON
// marshaler or decoder is caught immediately.
func populateAllFields(t *testing.T, v reflect.Value, seq *int) {
	t.Helper()
	switch v.Kind() {
	case reflect.Pointer:
		elem := reflect.New(v.Type().Elem())
		populateAllFields(t, elem.Elem(), seq)
		v.Set(elem)
	case reflect.Struct:
		// Special-case UserContent (custom JSON union of Text or Blocks).
		if v.Type() == reflect.TypeOf(UserContent{}) {
			*seq++
			v.Set(reflect.ValueOf(UserContent{Text: "user-text"}))
			return
		}
		for i := range v.NumField() {
			f := v.Field(i)
			if !f.CanSet() {
				continue
			}
			populateAllFields(t, f, seq)
		}
	case reflect.String:
		*seq++
		v.SetString("val-" + string(rune('a'+(*seq%26))))
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int64:
		*seq++
		v.SetInt(int64(*seq))
	case reflect.Float64:
		*seq++
		v.SetFloat(float64(*seq) + 0.25)
	case reflect.Slice:
		if v.Type().Elem() == reflect.TypeOf((*Content)(nil)).Elem() {
			v.Set(reflect.ValueOf([]Content{&TextContent{Text: "c", TextSignature: "sig"}}))
			return
		}
		sl := reflect.MakeSlice(v.Type(), 1, 1)
		populateAllFields(t, sl.Index(0), seq)
		v.Set(sl)
	case reflect.Map:
		m := reflect.MakeMap(v.Type())
		k := reflect.ValueOf("k")
		var val reflect.Value
		if v.Type().Elem().Kind() == reflect.Interface {
			val = reflect.ValueOf("v")
		} else {
			val = reflect.New(v.Type().Elem()).Elem()
			populateAllFields(t, val, seq)
		}
		m.SetMapIndex(k, val)
		v.Set(m)
	case reflect.Interface:
		v.Set(reflect.ValueOf("any-val"))
	default:
		t.Fatalf("unsupported field kind %s (%s) in populateAllFields", v.Kind(), v.Type())
	}
}

// assertJSONHasEveryTag checks that every exported struct field with a json
// tag (and nested struct fields) is present as a key in the marshaled JSON.
func assertJSONHasEveryTag(t *testing.T, typ reflect.Type, obj map[string]any, path string) {
	t.Helper()
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if typ.Kind() != reflect.Struct || typ == reflect.TypeOf(UserContent{}) {
		return
	}
	for i := range typ.NumField() {
		f := typ.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name == "" {
			name = f.Name
		}
		val, ok := obj[name]
		if !ok {
			t.Errorf("%s: missing JSON key %q (struct field %s.%s)", path, name, typ.Name(), f.Name)
			continue
		}
		ft := f.Type
		if ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if ft.Kind() == reflect.Struct && ft != reflect.TypeOf(UserContent{}) {
			sub, ok := val.(map[string]any)
			if !ok {
				t.Errorf("%s.%s: expected JSON object, got %T", path, name, val)
				continue
			}
			assertJSONHasEveryTag(t, ft, sub, path+"."+name)
		}
		if ft.Kind() == reflect.Slice && ft.Elem().Kind() == reflect.Struct {
			arr, ok := val.([]any)
			if !ok || len(arr) == 0 {
				t.Errorf("%s.%s: expected non-empty JSON array, got %T", path, name, val)
				continue
			}
			if sub, ok := arr[0].(map[string]any); ok {
				assertJSONHasEveryTag(t, ft.Elem(), sub, path+"."+name+"[0]")
			}
		}
	}
}

// TestHandWrittenJSONCoversEveryStructField populates every exported field of
// every type with a hand-written JSON encoder/decoder, verifies every struct
// field's JSON key is written, and verifies round-trip decode equality. Adding
// a new field to any of these structs without updating the JSON code will fail
// this test immediately.
func TestHandWrittenJSONCoversEveryStructField(t *testing.T) {
	contentTypes := []Content{
		&TextContent{},
		&ThinkingContent{},
		&ImageContent{},
		&ToolCall{},
	}
	for _, proto := range contentTypes {
		seq := 0
		val := reflect.New(reflect.TypeOf(proto).Elem())
		populateAllFields(t, val.Elem(), &seq)
		c := val.Interface().(Content)
		name := reflect.TypeOf(proto).Elem().Name()

		raw, err := json.Marshal(c)
		if err != nil {
			t.Fatalf("%s marshal: %v", name, err)
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("%s unmarshal map: %v", name, err)
		}
		assertJSONHasEveryTag(t, reflect.TypeOf(c), obj, name)

		got, err := DecodeContent(raw)
		if err != nil {
			t.Fatalf("%s DecodeContent: %v", name, err)
		}
		if !reflect.DeepEqual(got, c) {
			t.Errorf("%s round-trip mismatch:\ngot:  %#v\nwant: %#v", name, got, c)
		}
	}

	// Test every hand-written message type (both full and fast-path shapes).
	msgProtos := []Message{
		&UserMessage{},
		&AssistantMessage{},
		&ToolResultMessage{},
	}
	for _, proto := range msgProtos {
		seq := 0
		val := reflect.New(reflect.TypeOf(proto).Elem())
		populateAllFields(t, val.Elem(), &seq)
		m := val.Interface().(Message)
		name := reflect.TypeOf(proto).Elem().Name()

		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("%s marshal: %v", name, err)
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("%s unmarshal map: %v", name, err)
		}
		assertJSONHasEveryTag(t, reflect.TypeOf(m), obj, name)

		got, err := DecodeMessage(raw)
		if err != nil {
			t.Fatalf("%s DecodeMessage: %v", name, err)
		}
		if !reflect.DeepEqual(got, m) {
			t.Errorf("%s DecodeMessage mismatch:\ngot:  %#v\nwant: %#v", name, got, m)
		}
		arrRaw, err := json.Marshal([]Message{m})
		if err != nil {
			t.Fatalf("%s marshal slice: %v", name, err)
		}
		gotSlice, err := DecodeMessages(arrRaw)
		if err != nil || len(gotSlice) != 1 || !reflect.DeepEqual(gotSlice[0], m) {
			t.Errorf("%s DecodeMessages mismatch: err=%v got=%#v want=%#v", name, err, gotSlice, m)
		}
	}

	// Guard conditional MarshalJSON shortcuts explicitly: populating every field
	// bypasses ToolResultMessage's fast path (which triggers only when Details
	// and AddedToolNames are empty), so check its exported field list AND test
	// the shortcut with all other fields populated.
	wantToolResultFields := []string{"ToolCallID", "ToolName", "Content", "Details", "AddedToolNames", "IsError", "Timestamp"}
	var gotToolResultFields []string
	trType := reflect.TypeOf(ToolResultMessage{})
	for i := range trType.NumField() {
		if f := trType.Field(i); f.IsExported() {
			gotToolResultFields = append(gotToolResultFields, f.Name)
		}
	}
	if !reflect.DeepEqual(gotToolResultFields, wantToolResultFields) {
		t.Fatalf("ToolResultMessage struct fields changed (%v vs %v): update ToolResultMessage.MarshalJSON fast path and this test",
			gotToolResultFields, wantToolResultFields)
	}

	seq := 0
	trVal := reflect.New(trType)
	populateAllFields(t, trVal.Elem(), &seq)
	trShort := trVal.Interface().(*ToolResultMessage)
	trShort.Details = nil
	trShort.AddedToolNames = nil
	trShort.Content = []Content{&TextContent{Text: "res", TextSignature: "rs"}}

	// Also verify the hand-written single-text fast path on ToolResultMessage
	// and string-content fast path on UserMessage round-trip cleanly.
	fastMsgs := []Message{
		&UserMessage{Content: UserContent{Text: "hello"}, Timestamp: 123},
		trShort,
	}
	for i, m := range fastMsgs {
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("fastMsg %d marshal: %v", i, err)
		}
		got, err := DecodeMessage(raw)
		if err != nil {
			t.Fatalf("fastMsg %d decode: %v", i, err)
		}
		if !reflect.DeepEqual(got, m) {
			t.Errorf("fastMsg %d round-trip mismatch:\ngot:  %#v\nwant: %#v", i, got, m)
		}
	}
}
