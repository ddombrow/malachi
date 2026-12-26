package coding

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/ddombrow/malachi/agent"
)

// MaxImageBytes is the largest image read returns inline.
const MaxImageBytes = 5 * 1024 * 1024

var imageTypes = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}

// readSeveral is read's advice on reading several files, and
// readSeveralWithScripts the same advice when the script tool is offered:
// the first alone would steer the model away from scripts. The others are for
// scripts that can also call a model on each file.
const (
	readSeveral            = "To read several files, call read once per file in the same response; the calls run in parallel. Do not combine files with cat."
	readSeveralWithScripts = "To read several files you need whole, call read once per file in the same response; the calls run in parallel. When you need only parts of them, read them in a script and return those parts. Do not combine files with cat."

	readSeveralManyCall   = "To read a few files you need whole, call read once per file in the same response; the calls run in parallel. When you need only parts of them, read them in a script and return those parts. When there are many to go through, do not read them all yourself: have a script call "
	readSeveralOnEach     = " on each. Do not combine files with cat."
	readSeveralWithLLM    = readSeveralManyCall + "llm" + readSeveralOnEach
	readSeveralWithDecide = readSeveralManyCall + "decide" + readSeveralOnEach
	readSeveralWithBoth   = readSeveralManyCall + "llm, or decide for a score or a label," + readSeveralOnEach
)

// NewReadTool returns the read tool rooted at cwd.
func NewReadTool(cwd string, opts ToolOptions) *agent.Tool {
	return &agent.Tool{
		Name:         "read",
		OutputSchema: readOutputSchema,
		Label:        "Read",
		Description: fmt.Sprintf("Read the contents of a file. Supports text files and images (jpg, png, gif, webp). "+
			"Images are sent to vision-capable models as attachments. Text output is truncated to "+
			"%d lines or %dKB (whichever is hit first). Use offset/limit for large files. When you need the "+
			"full file, continue with offset until complete.", MaxOutputLines, MaxOutputBytes/1024),
		PromptSnippet: "Read file contents",
		PromptGuidelines: []string{
			"Use read to examine files instead of cat or sed.",
			readSeveral,
		},
		Parallel: true,
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":   map[string]any{"type": "string", "description": "Path to the file to read"},
				"offset": map[string]any{"type": "integer", "description": "Line number to start reading from"},
				"limit":  map[string]any{"type": "integer", "description": "Maximum number of lines to read"},
			},
			"required": []string{"path"},
		},
		Execute: func(_ context.Context, _ string, args map[string]any, _ func(agent.ToolResult)) (agent.ToolResult, error) {
			return executeRead(cwd, opts, args)
		},
	}
}

func executeRead(cwd string, opts ToolOptions, args map[string]any) (agent.ToolResult, error) {
	raw, path, err := pathArg(args, cwd)
	if err != nil {
		return agent.ToolResult{}, err
	}
	if err := opts.policy().CheckRead(path); err != nil {
		return agent.ToolResult{}, err
	}
	offset, _, err := optInt(args, "offset")
	if err != nil {
		return agent.ToolResult{}, err
	}
	limit, hasLimit, err := optInt(args, "limit")
	if err != nil {
		return agent.ToolResult{}, err
	}
	if offset < 0 {
		return agent.ToolResult{}, fmt.Errorf("offset must be at least 0")
	}
	if hasLimit && limit < 1 {
		return agent.ToolResult{}, fmt.Errorf("limit must be at least 1")
	}

	// OpenRead judges the file actually opened, so a symlink swapped after
	// the check above still cannot reach a hidden file.
	f, err := opts.policy().OpenRead(path)
	if err != nil {
		if os.IsNotExist(err) {
			return agent.ToolResult{}, fmt.Errorf("File not found: %s.%s", path, notFoundHint(cwd, path, opts.policy()))
		}
		return agent.ToolResult{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return agent.ToolResult{}, err
	}
	if info.IsDir() {
		return agent.ToolResult{}, fmt.Errorf("Path is a directory: %s. Use bash with ls to list it", path)
	}

	// Read the first chunk directly into a pooled buffer so we can both sniff
	// the content type (first 512 bytes) and reuse the already-read bytes for
	// text scanning without an extra 512-byte read or unaligned offsets.
	bufPtr := readScanPool.Get().(*[]byte)
	defer readScanPool.Put(bufPtr)
	buf := *bufPtr
	n, rerr := readChunk(f, buf)
	if rerr != nil && rerr != io.EOF {
		return agent.ToolResult{}, rerr
	}
	mime := http.DetectContentType(buf[:min(n, 512)])
	if imageTypes[mime] {
		size := info.Size()
		if size > MaxImageBytes {
			return agent.ToolResult{
				Content: []agent.Content{&agent.TextContent{Text: fmt.Sprintf(
					"Read image file [%s]\n[Image omitted: %s exceeds the %s inline limit.]",
					mime, FormatSize(int(size)), FormatSize(MaxImageBytes))}},
				Details: map[string]any{"path": path, "mime_type": mime, "bytes": size},
			}, nil
		}
		var data []byte
		if rerr == io.EOF {
			data = append([]byte(nil), buf[:n]...)
		} else {
			rest, err := io.ReadAll(io.LimitReader(f, MaxImageBytes))
			if err != nil {
				return agent.ToolResult{}, err
			}
			data = make([]byte, n+len(rest))
			copy(data, buf[:n])
			copy(data[n:], rest)
		}
		return agent.ToolResult{
			Content: []agent.Content{
				&agent.TextContent{Text: fmt.Sprintf("Read image file [%s]", mime)},
				&agent.ImageContent{Data: base64.StdEncoding.EncodeToString(data), MimeType: mime},
			},
			Details: map[string]any{"path": path, "mime_type": mime, "bytes": len(data)},
		}, nil
	}
	if mime == "application/pdf" {
		// Converting documents is for a tool made for it, such as an MCP
		// document converter, not for read.
		return agent.ToolResult{}, fmt.Errorf("Cannot read %s: it is a PDF, which read does not convert; use a document conversion tool if one is available", path)
	}

	// Text: stream the file, keeping only the requested window and only as
	// much of it as the display limits can use. Lines past those limits are
	// counted, not kept, so a huge file costs time, not memory.
	first := true
	firstEOF := rerr == io.EOF
	scan := func(keep int, want func(int) bool, emit func(int, []byte, int)) (int, bool, error) {
		if first {
			first = false
			return scanLinesBuf(f, buf, n, firstEOF, keep, want, emit)
		}
		if firstEOF {
			return scanLinesBuf(nil, buf, n, true, keep, want, emit)
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return 0, false, err
		}
		return scanLinesBuf(f, buf, 0, false, keep, want, emit)
	}
	return readWindowScan(raw, path, scan, offset, limit, hasLimit)
}

// readChunk reads up to len(buf) bytes from r, retrying short reads until buf
// is full or EOF (matching io.ReadFull but returning EOF cleanly on short final
// reads).
func readChunk(r io.Reader, buf []byte) (int, error) {
	n := 0
	for n < len(buf) {
		k, err := r.Read(buf[n:])
		n += k
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// pastEndTailLines is how much of the end of a file read shows when asked
// for an offset past it.
const pastEndTailLines = 50

// pastEndError is an offset beyond the last line of the content.
type pastEndError struct{ offset, total int }

func (e *pastEndError) Error() string {
	return fmt.Sprintf("Offset %d is beyond end of file (%d lines total)", e.offset, e.total)
}

// readWindow is readText, except that an offset past the end shows the end
// of the file instead of failing: the model asked for more than there is,
// usually from a wrong guess at the length, and the last lines plus the
// real length answer it in one call. open must return the content from the
// start each time it is called.
func readWindow(raw, path string, open func() (io.Reader, error), offset, limit int, hasLimit bool) (agent.ToolResult, error) {
	scan := func(keep int, want func(int) bool, emit func(int, []byte, int)) (int, bool, error) {
		content, err := open()
		if err != nil {
			return 0, false, err
		}
		return scanLinesWindow(content, keep, want, emit)
	}
	return readWindowScan(raw, path, scan, offset, limit, hasLimit)
}

type lineScanFunc func(keep int, want func(int) bool, emit func(int, []byte, int)) (int, bool, error)

func readWindowScan(raw, path string, scan lineScanFunc, offset, limit int, hasLimit bool) (agent.ToolResult, error) {
	result, err := readTextScan(raw, path, scan, offset, limit, hasLimit)
	past, ok := err.(*pastEndError)
	if !ok {
		return result, err
	}
	n := pastEndTailLines
	if hasLimit {
		n = min(limit, n)
	}
	start := max(past.total-n+1, 1)
	result, err = readTextScan(raw, path, scan, start, n, true)
	if err != nil {
		return agent.ToolResult{}, err
	}
	note := fmt.Sprintf("[Offset %d is past the end of the file, which has %d lines. Showing lines %d-%d.]\n\n",
		past.offset, past.total, start, past.total)
	result.Content = []agent.Content{&agent.TextContent{Text: note + result.Text()}}
	return result, nil
}

var readScanPool = sync.Pool{
	New: func() any {
		b := make([]byte, 256*1024)
		return &b
	},
}

func readText(raw, path string, content io.Reader, offset, limit int, hasLimit bool) (agent.ToolResult, error) {
	return readTextScan(raw, path, func(keep int, want func(int) bool, emit func(int, []byte, int)) (int, bool, error) {
		return scanLinesWindow(content, keep, want, emit)
	}, offset, limit, hasLimit)
}

func readTextScan(raw, path string, scan lineScanFunc, offset, limit int, hasLimit bool) (agent.ToolResult, error) {
	start := 0
	if offset > 0 {
		start = offset - 1
	}
	endLimit := -1
	if hasLimit {
		endLimit = start + limit
	}
	var (
		keptBuf   strings.Builder
		keptLines int
		window    int // lines in the requested window
		firstLen  int // full length of the window's first line
	)
	wantLine := func(i int) bool {
		if i < start || (endLimit >= 0 && i >= endLimit) {
			return false
		}
		return window == 0 || (keptLines < MaxOutputLines+2 && keptBuf.Len() <= MaxOutputBytes)
	}
	total, valid, err := scan(MaxOutputBytes+1, wantLine,
		func(i int, line []byte, full int) {
			if i < start || (endLimit >= 0 && i >= endLimit) {
				return
			}
			if window == 0 {
				firstLen = full
			}
			window++
			// One line over the line limit (two, in case the last is a
			// trailing empty line) or one line past the byte limit is enough
			// for TruncateHead to reach the same decision as on the whole.
			if keptLines < MaxOutputLines+2 && keptBuf.Len() <= MaxOutputBytes {
				if keptLines == 0 {
					grow := MaxOutputBytes + 256
					if hasLimit && limit < 512 {
						grow = min(limit*80, grow)
					}
					keptBuf.Grow(grow)
				} else {
					keptBuf.WriteByte('\n')
				}
				keptBuf.Write(line)
				keptLines++
			}
		})
	if err != nil {
		return agent.ToolResult{}, err
	}
	if !valid {
		return agent.ToolResult{}, fmt.Errorf("Cannot read %s: file is not UTF-8 text or a supported image", path)
	}
	if start >= total {
		return agent.ToolResult{}, &pastEndError{offset, total}
	}
	end := total
	if hasLimit {
		end = min(start+limit, total)
	}
	selected := keptBuf.String()

	t := TruncateHead(selected, MaxOutputLines, MaxOutputBytes)
	startDisplay := start + 1
	var out string
	switch {
	case t.FirstLineTooBig:
		out = fmt.Sprintf("[Line %d is %s, exceeds %s limit. Use bash: sed -n '%dp' %s | head -c %d]",
			startDisplay, FormatSize(firstLen), FormatSize(MaxOutputBytes), startDisplay, raw, MaxOutputBytes)
	case t.Truncated:
		endDisplay := startDisplay + t.OutputLines - 1
		limitNote := ""
		if t.TruncatedBy == "bytes" {
			limitNote = fmt.Sprintf(" (%s limit)", FormatSize(MaxOutputBytes))
		}
		out = fmt.Sprintf("%s\n\n[Showing lines %d-%d of %d%s. Use offset=%d to continue.]",
			t.Content, startDisplay, endDisplay, total, limitNote, endDisplay+1)
	case hasLimit && end < total:
		out = fmt.Sprintf("%s\n\n[%d more lines in file. Use offset=%d to continue.]", t.Content, total-end, end+1)
	default:
		out = t.Content
	}
	details := map[string]any{"path": path, "truncation": t}
	return agent.ToolResult{
		Content: []agent.Content{&agent.TextContent{Text: out}},
		Details: details,
	}, nil
}

// scanLines reads text from r and calls emit for every line, numbered from
// 0. CRLF and a lone CR are line breaks like LF, as when the whole file was
// normalized and split, and a final line is emitted even when empty, so the
// count matches strings.Split. emit receives at most keep bytes of each line
// (the slice is reused; copy it to keep it) and the line's full length. It
// returns the number of lines and whether the whole stream was valid UTF-8.
func scanLines(r io.Reader, keep int, emit func(i int, line []byte, full int)) (lines int, validUTF8 bool, err error) {
	return scanLinesWindow(r, keep, nil, emit)
}

func scanLinesWindow(r io.Reader, keep int, want func(i int) bool, emit func(i int, line []byte, full int)) (lines int, validUTF8 bool, err error) {
	bufPtr := readScanPool.Get().(*[]byte)
	defer readScanPool.Put(bufPtr)
	return scanLinesBuf(r, *bufPtr, 0, false, keep, want, emit)
}

func scanLinesBuf(r io.Reader, buf []byte, initN int, initEOF bool, keep int, want func(i int) bool, emit func(i int, line []byte, full int)) (lines int, validUTF8 bool, err error) {
	var (
		cur    []byte
		curLen int
		prevCR bool
		carry  []byte // an incomplete UTF-8 sequence split across reads
		idx    int
	)
	validUTF8 = true
	endLine := func() {
		if want == nil || want(idx) {
			emit(idx, cur, curLen)
		}
		idx++
		cur, curLen = cur[:0], 0
	}
	first := initN > 0 || initEOF
	for {
		var n int
		var rerr error
		if first {
			first = false
			n = initN
			if initEOF {
				rerr = io.EOF
			}
		} else {
			n, rerr = r.Read(buf)
		}
		chunk := buf[:n]
		if validUTF8 && n > 0 {
			var data []byte
			if len(carry) == 0 {
				data = chunk
			} else {
				data = append(carry, chunk...)
			}
			cut := len(data)
			// Hold back a trailing partial rune for the next read.
			for back := 1; back <= utf8.UTFMax-1 && back <= len(data); back++ {
				if utf8.RuneStart(data[len(data)-back]) {
					if !utf8.FullRune(data[len(data)-back:]) {
						cut = len(data) - back
					}
					break
				}
			}
			if !utf8.Valid(data[:cut]) {
				validUTF8 = false
			}
			if cut < len(data) {
				carry = append(carry[:0], data[cut:]...)
			} else {
				carry = carry[:0]
			}
		}
		if len(chunk) > 0 {
			hasCR := prevCR || bytes.IndexByte(chunk, '\r') >= 0
			if !hasCR {
				// Fast LF-only path using SIMD bytes.IndexByte.
				for len(chunk) > 0 {
					need := want == nil || want(idx)
					k := bytes.IndexByte(chunk, '\n')
					if k < 0 {
						if need {
							if room := keep - len(cur); room > 0 {
								cur = append(cur, chunk[:min(len(chunk), room)]...)
							}
							curLen += len(chunk)
						}
						break
					}
					if need {
						seg := chunk[:k]
						if len(cur) == 0 && len(seg) <= keep {
							emit(idx, seg, len(seg))
							idx++
						} else {
							if room := keep - len(cur); room > 0 {
								cur = append(cur, seg[:min(len(seg), room)]...)
							}
							curLen += len(seg)
							endLine()
						}
					} else {
						idx++
						cur, curLen = cur[:0], 0
					}
					chunk = chunk[k+1:]
				}
			} else {
				for len(chunk) > 0 {
					if prevCR {
						prevCR = false
						if chunk[0] == '\n' {
							chunk = chunk[1:]
							continue
						}
					}
					k := bytes.IndexAny(chunk, "\r\n")
					seg := chunk
					if k >= 0 {
						seg = chunk[:k]
					}
					if want == nil || want(idx) {
						if room := keep - len(cur); room > 0 {
							cur = append(cur, seg[:min(len(seg), room)]...)
						}
						curLen += len(seg)
					}
					if k < 0 {
						break
					}
					prevCR = chunk[k] == '\r'
					endLine()
					chunk = chunk[k+1:]
				}
			}
		}
		if rerr == io.EOF {
			if len(carry) > 0 {
				validUTF8 = false
			}
			endLine()
			return idx, validUTF8, nil
		}
		if rerr != nil {
			return idx, validUTF8, rerr
		}
	}
}
