package tui

import (
	"strings"
	"sync"

	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/rivo/uniseg"
)

// lexCells splits code into lines of cells styled by st's syntax colors.
// lang is a language name or a file name; one chroma does not know leaves
// the code plain.
func lexCells(code, lang string, st *mdStyles) [][]cell {
	lineCount := strings.Count(code, "\n") + 1
	lines := make([][]cell, 0, lineCount)
	var line []cell
	add := func(s string, style *mdStyle) {
		for s != "" {
			if s[0] == '\n' {
				lines, line = append(lines, line), nil
				s = s[1:]
				continue
			}
			var g string
			var gw int
			if s[0] < 0x80 {
				g, s, gw = s[:1], s[1:], 1
			} else {
				g, s, gw, _ = uniseg.FirstGraphemeClusterInString(s, -1)
			}
			line = append(line, cell{g: g, w: gw, st: style})
		}
	}
	lexTokens(code, lang, st, add)
	return append(lines, line)
}

// lexTokens streams syntax-highlighted (text, style) spans for code in exact
// byte order so concatenating every emitted text equals code verbatim.
func lexTokens(code, lang string, st *mdStyles, emit func(s string, style *mdStyle)) {
	if code == "" {
		return
	}
	if lang != "" {
		if isGoLang(lang) {
			highlightGo(code, st, emit)
			return
		}
		if isDiffLang(lang) {
			highlightDiff(code, st, emit)
			return
		}
		if it := tokenise(code, lang); it != nil {
			for t := it(); t != chroma.EOF; t = it() {
				if t.Value != "" {
					emit(t.Value, st.token(t.Type))
				}
			}
			return
		}
	}
	emit(code, &st.codeBlock)
}

func isGoLang(lang string) bool {
	if lang == "go" || lang == "Go" || lang == "golang" {
		return true
	}
	return len(lang) > 3 && strings.EqualFold(lang[len(lang)-3:], ".go")
}

func isDiffLang(lang string) bool {
	if lang == "diff" || lang == "patch" {
		return true
	}
	return (len(lang) > 5 && strings.EqualFold(lang[len(lang)-5:], ".diff")) ||
		(len(lang) > 6 && strings.EqualFold(lang[len(lang)-6:], ".patch"))
}

// tokenise lexes code as lang, or returns nil for a language chroma does
// not know (or none: guessing would color prose as code).
func tokenise(code, lang string) chroma.Iterator {
	if lang == "" {
		return nil
	}
	lexer := lexerFor(lang)
	if lexer == nil {
		return nil
	}
	it, err := lexer.Tokenise(nil, code)
	if err != nil {
		return nil
	}
	return it
}

// lexerCache holds lexerFor's answers (already wrapped in chroma.Coalesce).
// Finding a lexer by file name matches globs against every lexer chroma has,
// which costs more than lexing most code: a diff, highlighting each hunk,
// paid it per hunk.
var lexerCache sync.Map // lang → chroma.Lexer, nil for none

// lexerFor is chroma's coalesced lexer for lang, a language or file name, or nil.
func lexerFor(lang string) chroma.Lexer {
	if l, ok := lexerCache.Load(lang); ok {
		lexer, _ := l.(chroma.Lexer)
		return lexer
	}
	lexer := lexers.Get(lang)
	if lexer != nil {
		lexer = chroma.Coalesce(lexer)
	}
	lexerCache.Store(lang, lexer)
	return lexer
}

// highlightDiff highlights unified diff lines directly without regex overhead.
func highlightDiff(code string, st *mdStyles, emit func(s string, style *mdStyle)) {
	for i := 0; i < len(code); {
		nl := strings.IndexByte(code[i:], '\n')
		end := len(code)
		if nl >= 0 {
			end = i + nl + 1
		}
		line := code[i:end]
		var style *mdStyle
		switch {
		case strings.HasPrefix(line, "@@"), strings.HasPrefix(line, "diff "), strings.HasPrefix(line, "index "):
			style = &st.syn.head
		case strings.HasPrefix(line, "+"):
			style = &st.syn.ins
		case strings.HasPrefix(line, "-"):
			style = &st.syn.del
		default:
			style = &st.codeBlock
		}
		emit(line, style)
		i = end
	}
}

// highlightGo is a zero-allocation Go syntax lexer mapping tokens onto our
// syntax styles. Every byte of code is emitted in order even on partial or
// malformed input while streaming.
func highlightGo(code string, st *mdStyles, emit func(s string, style *mdStyle)) {
	n := len(code)
	plainStart := 0
	flushPlain := func(to int) {
		if to > plainStart {
			emit(code[plainStart:to], &st.codeBlock)
			plainStart = to
		}
	}
	afterFunc := false
	for i := 0; i < n; {
		c := code[i]
		// Comments: // or /*
		if c == '/' && i+1 < n {
			next := code[i+1]
			if next == '/' {
				flushPlain(i)
				end := i + 2
				for end < n && code[end] != '\n' {
					end++
				}
				emit(code[i:end], &st.syn.comment)
				i, plainStart = end, end
				continue
			}
			if next == '*' {
				flushPlain(i)
				end := i + 2
				if k := strings.Index(code[end:], "*/"); k >= 0 {
					end += k + 2
				} else {
					end = n
				}
				emit(code[i:end], &st.syn.comment)
				i, plainStart = end, end
				continue
			}
		}
		// Strings and rune literals: ", ', `
		if c == '"' || c == '\'' {
			flushPlain(i)
			quote := c
			end := i + 1
			for end < n {
				b := code[end]
				if b == '\n' {
					break
				}
				end++
				if b == '\\' && end < n && code[end] != '\n' {
					end++
					continue
				}
				if b == quote {
					break
				}
			}
			emit(code[i:end], &st.syn.str)
			i, plainStart = end, end
			afterFunc = false
			continue
		}
		if c == '`' {
			flushPlain(i)
			end := i + 1
			if k := strings.IndexByte(code[end:], '`'); k >= 0 {
				end += k + 1
			} else {
				end = n
			}
			emit(code[i:end], &st.syn.str)
			i, plainStart = end, end
			afterFunc = false
			continue
		}
		// Numbers
		if (c >= '0' && c <= '9') || (c == '.' && i+1 < n && code[i+1] >= '0' && code[i+1] <= '9') {
			flushPlain(i)
			end := i + 1
			for end < n {
				b := code[end]
				if (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b == '.' {
					end++
					if (b == 'e' || b == 'E' || b == 'p' || b == 'P') && end < n && (code[end] == '+' || code[end] == '-') {
						end++
					}
					continue
				}
				break
			}
			emit(code[i:end], &st.syn.num)
			i, plainStart = end, end
			afterFunc = false
			continue
		}
		// Identifiers and keywords
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' {
			end := i + 1
			for end < n {
				b := code[end]
				if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' {
					end++
					continue
				}
				break
			}
			word := code[i:end]
			var style *mdStyle
			switch {
			case isGoKeyword(word):
				style = &st.syn.keyword
				afterFunc = word == "func"
			case isGoConst(word):
				style = &st.syn.num
				afterFunc = false
			case isGoTypeOrBuiltin(word):
				style = &st.syn.typ
				afterFunc = false
			case afterFunc || (end < n && code[end] == '('):
				style = &st.syn.fn
				afterFunc = false
			default:
				afterFunc = false
			}
			if style != nil {
				flushPlain(i)
				emit(word, style)
				plainStart = end
			}
			i = end
			continue
		}
		if c != ' ' && c != '\t' {
			afterFunc = false
		}
		i++
	}
	flushPlain(n)
}

func isGoKeyword(s string) bool {
	switch s {
	case "break", "case", "chan", "const", "continue",
		"default", "defer", "else", "fallthrough", "for",
		"func", "go", "goto", "if", "import",
		"interface", "map", "package", "range", "return",
		"select", "struct", "switch", "type", "var":
		return true
	}
	return false
}

func isGoConst(s string) bool {
	switch s {
	case "true", "false", "nil", "iota":
		return true
	}
	return false
}

func isGoTypeOrBuiltin(s string) bool {
	switch s {
	case "any", "bool", "byte", "comparable", "complex64", "complex128",
		"error", "float32", "float64",
		"int", "int8", "int16", "int32", "int64",
		"rune", "string",
		"uint", "uint8", "uint16", "uint32", "uint64", "uintptr",
		"append", "cap", "clear", "close", "complex", "copy", "delete",
		"imag", "len", "make", "max", "min", "new", "panic", "print",
		"println", "real", "recover":
		return true
	}
	return false
}
