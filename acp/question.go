package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ddombrow/malachi/coding"
)

// The agent's questions become an ACP form (elicitation/create): for each
// question a field with its options, and one to type an answer in, since a
// form cannot offer both in one field.

const customAnswerTitle = "Or type your own answer"

// questionFields names question i's fields. Zed sorts a form's fields by
// name, so the names sort in the order of the questions.
func questionFields(i int) (choice, custom string) {
	choice = fmt.Sprintf("q%03d", i+1)
	return choice, choice + "_custom"
}

func questionForm(sessionID string, questions []coding.Question) elicitationParams {
	p := elicitationParams{SessionID: sessionID, Mode: "form"}
	p.RequestedSchema.Type = "object"
	p.RequestedSchema.Properties = map[string]formField{}
	alone := len(questions) == 1
	if alone {
		p.Message = questions[0].Question
	} else {
		p.Message = fmt.Sprintf("%d questions", len(questions))
	}
	for i, q := range questions {
		choice, custom := questionFields(i)
		title := func(s string) string {
			if alone {
				return s // the message is the question
			}
			return q.Question
		}
		if len(q.Options) == 0 {
			p.RequestedSchema.Properties[custom] = formField{Type: "string", Title: title("Your answer")}
			if alone {
				p.RequestedSchema.Required = []string{custom}
			}
			continue
		}
		if q.Multiple {
			p.RequestedSchema.Properties[choice] = formField{Type: "array", Title: title("Choose any"), Items: &formItems{Type: "string", Enum: q.Options}}
		} else {
			p.RequestedSchema.Properties[choice] = formField{Type: "string", Title: title("Choose one"), Enum: q.Options}
		}
		p.RequestedSchema.Properties[custom] = formField{Type: "string", Title: customAnswerTitle}
	}
	return p
}

// formAnswers reads the answers out of a submitted form. A typed answer
// replaces the option chosen, or joins them where several may be.
func formAnswers(questions []coding.Question, content map[string]json.RawMessage) ([][]string, error) {
	field := func(name string, v any) error {
		raw, ok := content[name]
		if !ok {
			return nil
		}
		if err := json.Unmarshal(raw, v); err != nil {
			return fmt.Errorf("field %s: %w", name, err)
		}
		return nil
	}
	answers := make([][]string, len(questions))
	for i, q := range questions {
		choice, custom := questionFields(i)
		var chosen []string
		var err error
		if q.Multiple {
			err = field(choice, &chosen)
		} else {
			var one *string
			// "" is how a client may write that none is chosen.
			if err = field(choice, &one); one != nil && *one != "" {
				chosen = []string{*one}
			}
		}
		if err != nil {
			return nil, err
		}
		for _, c := range chosen {
			if !slices.Contains(q.Options, c) {
				return nil, fmt.Errorf("field %s: %q is not one of the options", choice, c)
			}
		}
		// In the order they were offered, which Zed does not keep.
		slices.SortFunc(chosen, func(a, b string) int { return slices.Index(q.Options, a) - slices.Index(q.Options, b) })
		var typed string
		if err := field(custom, &typed); err != nil {
			return nil, err
		}
		if typed = strings.TrimSpace(typed); typed != "" {
			if !q.Multiple {
				chosen = nil
			}
			chosen = append(chosen, typed)
		}
		answers[i] = chosen
	}
	return answers, nil
}

// askQuestion shows the form without holding up the session's events, and
// settles the question with what comes back.
func (as *acpSession) askQuestion(e coding.QuestionEvent) {
	ctx, cancel := context.WithCancel(context.Background())
	as.mu.Lock()
	if as.closed {
		as.mu.Unlock()
		cancel()
		return
	}
	as.asked, as.closeForm = e.Questions, cancel
	as.forms.Add(1) // under mu: close waits only once it has set closed
	as.mu.Unlock()
	go func() {
		defer as.forms.Done()
		defer cancel()
		var res elicitationResult
		err := as.sv.c.call(ctx, "elicitation/create", questionForm(as.id, e.Questions), &res)
		if err == nil && res.Action == "accept" {
			var answers [][]string
			if answers, err = formAnswers(e.Questions, res.Content); err == nil {
				// Refused only when the run ended first: nobody waits for it.
				_ = as.s.AnswerQuestion(e.ID, answers)
				return
			}
		}
		if ctx.Err() != nil || errors.Is(err, errClosed) {
			return // the run asking it has ended, or is about to
		}
		// A question already closed did not fail: its run ended.
		if open := as.s.DismissQuestion(e.ID) == nil; open && err != nil {
			as.notice("warning", "The question went unanswered", "The editor could not ask the agent's question: "+err.Error())
		}
	}()
}

// questionClosed takes down a form nobody needs to answer any more, and
// shows the answers, which the editor's form does not once it is submitted.
func (as *acpSession) questionClosed(e coding.QuestionClosedEvent) {
	as.mu.Lock()
	asked, closeForm := as.asked, as.closeForm
	as.asked, as.closeForm = nil, nil
	as.mu.Unlock()
	if closeForm != nil {
		closeForm()
	}
	// The form is gone before the client hears that the turn has ended.
	as.forms.Wait()
	if text := e.Notice(asked); text != "" && !e.Dismissed {
		as.notice("info", "Your answer", text)
	}
}
