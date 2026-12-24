package codemode

import (
	"context"
	"testing"
)

// Starting the engine: compiling the interpreter, and finding it compiled
// by an earlier run.
func BenchmarkNewEngine(b *testing.B) {
	start := func(b *testing.B, cacheDir string) {
		e, err := NewEngine(context.Background(), cacheDir)
		if err != nil {
			b.Fatal(err)
		}
		e.Close(context.Background())
	}
	b.Run("compile", func(b *testing.B) {
		for b.Loop() {
			start(b, "")
		}
	})
	b.Run("cached", func(b *testing.B) {
		dir := b.TempDir()
		start(b, dir)
		for b.Loop() {
			start(b, dir)
		}
	})
}

func BenchmarkScript(b *testing.B) {
	e, err := NewEngine(context.Background(), "")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { e.Close(context.Background()) })
	for _, c := range []struct{ name, code string }{
		{"empty", `return 1`}, // a fresh interpreter and nothing else
		{"calls=100", `return (await Promise.all(Array.from({length: 100}, (_, i) => tools.read({path: "f" + i})))).length`},
		{"compute", `let n = 0; for (let i = 0; i < 100000; i++) n += i % 7; return n`},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				out, err := e.Run(context.Background(), Script{Code: c.code}, echo)
				if err != nil || out.Error != "" {
					b.Fatal(err, out.Error)
				}
			}
		})
	}
}
