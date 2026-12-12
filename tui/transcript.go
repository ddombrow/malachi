package tui

import (
	"slices"
	"strings"

	"github.com/ddombrow/malachi/agent"
)

// block is one transcript item. It keeps a render function rather than
// fixed text so the whole transcript re-wraps when the terminal is resized
// or the theme changes.
type block struct {
	render func(r *renderer) string
}

// transcript is the conversation shown in the viewport. Rendering is cached
// per renderer as lines, and appending only renders the new blocks, so long
// sessions stay cheap to redraw.
type transcript struct {
	blocks []block

	cacheFor *renderer
	cacheN   int
	cache    []string
	starts   []int // starts[i] is the cache line where block i begins

	// watch is the open run of reads of one job, drawn as block watchAt;
	// anything but a quiet turn added after it ends the run.
	watch   *jobWatch
	watchAt int
}

func (t *transcript) add(f func(r *renderer) string) {
	t.watch = nil
	t.blocks = append(t.blocks, block{render: f})
}

// addQuiet adds an assistant turn that shows no more than a thinking
// marker: it does not end a run of job reads, and is folded away with it.
func (t *transcript) addQuiet(f func(r *renderer) string) {
	t.blocks = append(t.blocks, block{render: f})
}

// addJobRead adds one read of job id's output: the open run's block is
// redrawn with it, dropping the quiet turns since, or a new run starts.
func (t *transcript) addJobRead(id string, res agent.ToolResult) {
	if w := t.watch; w != nil && w.id == id {
		t.truncate(t.watchAt)
	} else {
		t.watch = &jobWatch{id: id}
	}
	w := t.watch
	w.add(res)
	t.watchAt = len(t.blocks)
	t.blocks = append(t.blocks, block{render: func(r *renderer) string { return r.jobWatch(w) }})
}

// truncate drops block n and those after it, and their rendered lines.
func (t *transcript) truncate(n int) {
	if n < t.cacheN {
		// A copy: the viewport may still hold the old cache.
		t.cache = slices.Clone(t.cache[:t.starts[n]])
		t.starts = t.starts[:n]
		t.cacheN = n
	}
	t.blocks = t.blocks[:n]
}

func (t *transcript) reset() {
	t.blocks = nil
	t.cacheFor, t.cacheN, t.cache, t.starts = nil, 0, nil, nil
	t.watch = nil
}

// lines renders the transcript with r, reusing previous work when r has not
// changed since the last call. The result is the cache itself: callers must
// not modify it.
func (t *transcript) lines(r *renderer) []string {
	if t.cacheFor != r {
		t.cacheFor, t.cacheN, t.cache, t.starts = r, 0, nil, nil
	}
	for ; t.cacheN < len(t.blocks); t.cacheN++ {
		t.starts = append(t.starts, len(t.cache))
		out := t.blocks[t.cacheN].render(r)
		if strings.TrimSpace(out) == "" {
			continue // e.g. an assistant turn that was only tool calls
		}
		// Blocks begin with a newline (item()), so each starts with the blank
		// line that separates it from the one before.
		t.cache = append(t.cache, strings.Split(out, "\n")...)
	}
	return t.cache
}

// text is the rendered transcript as one string.
func (t *transcript) text(r *renderer) string {
	return strings.Join(t.lines(r), "\n")
}
