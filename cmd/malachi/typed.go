package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/ddombrow/malachi/coding"
)

// defaultTypedTimeout bounds -embed and -decide when -timeout is not given.
const defaultTypedTimeout = 2 * time.Minute

// otherFlags lists the flags set on the command line besides allowed, as
// "-name", for the modes that run no agent and refuse an agent's flags.
func otherFlags(allowed ...string) []string {
	var out []string
	flag.Visit(func(f *flag.Flag) {
		for _, a := range allowed {
			if f.Name == a {
				return
			}
		}
		out = append(out, "-"+f.Name)
	})
	return out
}

// typedOptions are -embed's and -decide's flags.
type typedOptions struct {
	model      string
	dimensions int
	questions  string // -decide's questions file
	timeout    time.Duration
	stdin      io.Reader
	stdout     io.Writer
}

// typedInput is the positional arguments, else all of stdin.
func typedInput(o typedOptions, args []string) ([]string, error) {
	if len(args) > 0 {
		return args, nil
	}
	data, err := io.ReadAll(o.stdin)
	if err != nil {
		return nil, err
	}
	if text := strings.TrimSpace(string(data)); text != "" {
		return []string{text}, nil
	}
	return nil, nil
}

func typedContext(o typedOptions) (context.Context, context.CancelFunc) {
	timeout := o.timeout
	if timeout <= 0 {
		timeout = defaultTypedTimeout
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	return ctx, func() { cancel(); stop() }
}

// embedRun prints the embedding model's vectors for each argument (or for
// stdin, as one text) as one line of JSON: RPC's embed reply.
func embedRun(settings *coding.Settings, o typedOptions, args []string) int {
	if o.model == "" {
		fmt.Fprintln(os.Stderr, "malachi: -embed needs -model, an embedding model such as opencode-go/gemini-embedding-2")
		return 2
	}
	input, err := typedInput(o, args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "malachi:", err)
		return 1
	}
	if len(input) == 0 {
		fmt.Fprintln(os.Stderr, "malachi: -embed needs texts: as arguments, each one text, or on stdin, as one")
		return 2
	}
	ctx, cancel := typedContext(o)
	defer cancel()
	reply, err := settings.Embed(ctx, o.model, input, o.dimensions)
	if err != nil {
		return callFailed(err)
	}
	return printJSON(o.stdout, reply)
}

// decideRun prints the decision model's answers to -questions' questions
// about the state (the arguments joined, or stdin) as one line of JSON:
// RPC's decide reply. A state that is a JSON object or array is sent as
// JSON; anything else, as text.
func decideRun(settings *coding.Settings, o typedOptions, args []string) int {
	if o.model == "" || o.questions == "" {
		fmt.Fprintln(os.Stderr, "malachi: -decide needs -model, a decision model such as opencode-go/jev-1.14, and -questions FILE")
		return 2
	}
	raw, err := os.ReadFile(o.questions)
	if err != nil {
		fmt.Fprintln(os.Stderr, "malachi: -questions:", err)
		return 2
	}
	questions, err := coding.ParseQuestions(raw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "malachi: %s: %v\n", o.questions, err)
		return 2
	}
	var text string
	if len(args) > 0 {
		text = strings.Join(args, " ")
	} else if in, err := typedInput(o, nil); err != nil {
		fmt.Fprintln(os.Stderr, "malachi:", err)
		return 1
	} else if len(in) > 0 {
		text = in[0]
	}
	if text == "" {
		fmt.Fprintln(os.Stderr, "malachi: -decide needs a state to judge: as arguments or on stdin")
		return 2
	}
	state := stateOf(text)
	ctx, cancel := typedContext(o)
	defer cancel()
	reply, err := settings.Decide(ctx, o.model, state, questions)
	if err != nil {
		return callFailed(err)
	}
	return printJSON(o.stdout, reply)
}

// stateOf is text as a JSON value when it is a JSON object or array, else
// the text itself.
func stateOf(text string) any {
	if t := strings.TrimSpace(text); strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
		dec := json.NewDecoder(strings.NewReader(t))
		dec.UseNumber() // numbers go to the model as written
		var v any
		if dec.Decode(&v) == nil && dec.Decode(&struct{}{}) == io.EOF {
			return v
		}
	}
	return text
}

// callFailed reports a failed -embed or -decide: exit 2 when the request
// itself is wrong, 1 when the call failed.
func callFailed(err error) int {
	fmt.Fprintln(os.Stderr, "malachi:", err)
	var re *coding.RequestError
	if errors.As(err, &re) {
		return 2
	}
	return 1
}

func printJSON(w io.Writer, v any) int {
	if err := json.NewEncoder(w).Encode(v); err != nil {
		fmt.Fprintln(os.Stderr, "malachi:", err)
		return 1
	}
	return 0
}
