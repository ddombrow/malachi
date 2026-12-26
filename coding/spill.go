package coding

import (
	"os"
	"path/filepath"
	"sync"
	"time"
)

// spillRetention is how long a spill directory left by a session that never
// closed (a crash, a kill) survives before a later Open removes it.
const spillRetention = 7 * 24 * time.Hour

// spillSweepInterval throttles housekeeping sweeps of the same spill root
// within one process: retention is a week, so sweeping once a minute is plenty.
const spillSweepInterval = time.Minute

var (
	spillSweepMu   sync.Mutex
	spillSweepLast = map[string]time.Time{}
)

// spillRoot holds one directory per open session for the full output of
// truncated commands. It is under the system temp directory, not the malachi
// home: the model reads these files back, and the home holds secrets.
func spillRoot() string { return filepath.Join(os.TempDir(), "malachi-spill") }

func sweepSpillMaybe(root string, now time.Time) {
	spillSweepMu.Lock()
	if last, ok := spillSweepLast[root]; ok && now.Sub(last) < spillSweepInterval {
		spillSweepMu.Unlock()
		return
	}
	spillSweepLast[root] = now
	spillSweepMu.Unlock()
	sweepSpill(root, now)
}

// sweepSpill removes spill directories untouched for longer than
// spillRetention. Errors are ignored: this is housekeeping.
func sweepSpill(root string, now time.Time) {
	f, err := os.Open(root)
	if err != nil {
		return
	}
	entries, err := f.ReadDir(-1)
	_ = f.Close()
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) < spillRetention {
			continue
		}
		_ = os.RemoveAll(filepath.Join(root, e.Name()))
	}
}
