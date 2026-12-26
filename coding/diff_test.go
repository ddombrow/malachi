package coding

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

// referenceUnifiedDiff is the unwindowed full-file implementation against which
// the windowed UnifiedDiff is verified across edge cases.
func referenceUnifiedDiff(path, oldText, newText string) (patch string, firstChanged int) {
	split := func(s string) []string {
		if s == "" {
			return nil
		}
		return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	}
	ops := diffLines(split(oldText), split(newText))
	const ctx = 3
	var b strings.Builder
	oldLine, newLine := 1, 1
	type pos struct{ o, n int }
	at := make([]pos, len(ops))
	for i, op := range ops {
		at[i] = pos{oldLine, newLine}
		switch op.kind {
		case ' ':
			oldLine++
			newLine++
		case '-':
			oldLine++
			if firstChanged == 0 {
				firstChanged = max(newLine, 1)
			}
		case '+':
			newLine++
			if firstChanged == 0 {
				firstChanged = newLine - 1
			}
		}
	}
	if firstChanged == 0 {
		return "", 0
	}
	fmt.Fprintf(&b, "--- %s\n+++ %s\n", path, path)
	for i := 0; i < len(ops); {
		if ops[i].kind == ' ' {
			i++
			continue
		}
		start := max(0, i-ctx)
		end := i
		for end < len(ops) {
			if ops[end].kind != ' ' {
				end++
				continue
			}
			run := end
			for run < len(ops) && ops[run].kind == ' ' {
				run++
			}
			if run < len(ops) && run-end <= 2*ctx {
				end = run
				continue
			}
			end = min(len(ops), end+ctx)
			break
		}
		var oldN, newN int
		for _, op := range ops[start:end] {
			if op.kind != '+' {
				oldN++
			}
			if op.kind != '-' {
				newN++
			}
		}
		oStart, nStart := at[start].o, at[start].n
		if oldN == 0 {
			oStart--
		}
		if newN == 0 {
			nStart--
		}
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", oStart, oldN, nStart, newN)
		for _, op := range ops[start:end] {
			b.WriteByte(op.kind)
			b.WriteString(op.text)
			b.WriteByte('\n')
		}
		i = end
	}
	return b.String(), firstChanged
}

func TestUnifiedDiffWindowMatchesReference(t *testing.T) {
	lines := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "line %03d\n", i)
		}
		return b.String()
	}
	base := lines(40)
	cases := []struct {
		name     string
		old, new string
	}{
		{"both_empty", "", ""},
		{"empty_to_text", "", "a\nb\n"},
		{"text_to_empty", "a\nb\n", ""},
		{"identical", base, base},
		{"single_line_replace", "a\n", "b\n"},
		{"bof_change", base, "HEADER\n" + base},
		{"eof_change", base, base + "FOOTER\n"},
		{"bof_delete", base, strings.TrimPrefix(base, "line 000\n")},
		{"eof_delete", base, strings.TrimSuffix(base, "line 039\n")},
		{"middle_edit", base, strings.Replace(base, "line 020\n", "LINE 020\n", 1)},
		{"two_distant_hunks", base, strings.Replace(strings.Replace(base, "line 005\n", "FIVE\n", 1), "line 035\n", "THIRTYFIVE\n", 1)},
		{"two_nearby_hunks", base, strings.Replace(strings.Replace(base, "line 015\n", "FIFTEEN\n", 1), "line 019\n", "NINETEEN\n", 1)},
		{"no_trailing_nl", "a\nb\nc", "a\nB\nc"},
		{"add_trailing_nl", "a\nb", "a\nb\n"},
		{"insert_blank_line", base, strings.Replace(base, "line 010\n", "line 010\n\n", 1)},
		{"delete_middle_block", base, strings.Replace(base, "line 010\nline 011\nline 012\n", "", 1)},
		{"delete_duplicate_line", "1\n2\n3\ndup\ndup\n6\n7\n8\n9\n", "1\n2\n3\ndup\n6\n7\n8\n9\n"},
		{"insert_duplicate_line", "1\n2\n3\ndup\n6\n7\n8\n9\n", "1\n2\n3\ndup\ndup\n6\n7\n8\n9\n"},
		{"delete_one_of_many_dups", "a\nb\nc\nx\nx\nx\nx\nd\ne\nf\ng\n", "a\nb\nc\nx\nx\nx\nd\ne\nf\ng\n"},
		{"delete_blank_among_blanks", "a\nb\nc\n\n\n\nd\ne\nf\ng\n", "a\nb\nc\n\n\nd\ne\nf\ng\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotPatch, gotFirst := UnifiedDiff("f.go", tc.old, tc.new)
			wantPatch, wantFirst := referenceUnifiedDiff("f.go", tc.old, tc.new)
			if gotPatch != wantPatch || gotFirst != wantFirst {
				t.Fatalf("first=%d (want %d)\ngot:\n%s\nwant:\n%s", gotFirst, wantFirst, gotPatch, wantPatch)
			}
		})
	}
}

func TestUnifiedDiffMatchesReferenceRandom(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	vocab := []string{"", "a", "b", "c", "dup", "foo bar", "foo baz"}
	mk := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = vocab[rng.IntN(len(vocab))]
		}
		return out
	}
	for trial := range 2000 {
		a := mk(rng.IntN(25))
		b := append([]string(nil), a...)
		edits := 1 + rng.IntN(4)
		for range edits {
			switch rng.IntN(3) {
			case 0: // delete
				if len(b) > 0 {
					idx := rng.IntN(len(b))
					b = append(b[:idx], b[idx+1:]...)
				}
			case 1: // insert
				idx := rng.IntN(len(b) + 1)
				v := vocab[rng.IntN(len(vocab))]
				b = append(b[:idx], append([]string{v}, b[idx:]...)...)
			case 2: // replace
				if len(b) > 0 {
					b[rng.IntN(len(b))] = vocab[rng.IntN(len(vocab))]
				}
			}
		}
		oldText := strings.Join(a, "\n")
		newText := strings.Join(b, "\n")
		if rng.IntN(2) == 0 && oldText != "" {
			oldText += "\n"
		}
		if rng.IntN(2) == 0 && newText != "" {
			newText += "\n"
		}
		gotPatch, gotFirst := UnifiedDiff("f.go", oldText, newText)
		wantPatch, wantFirst := referenceUnifiedDiff("f.go", oldText, newText)
		if gotPatch != wantPatch || gotFirst != wantFirst {
			t.Fatalf("trial %d mismatch (first=%d want %d)\nold=%q\nnew=%q\ngot:\n%s\nwant:\n%s",
				trial, gotFirst, wantFirst, oldText, newText, gotPatch, wantPatch)
		}
	}
}
