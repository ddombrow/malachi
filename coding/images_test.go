package coding

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ddombrow/malachi/agent"
)

// A provider made before its endpoint's model list arrives sends images
// once the list says the model takes them: the first session in a process
// makes its provider before the prefetch has an answer.
func TestImagesFollowTheModelListThatArrivesLater(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_, _ = io.WriteString(w, `{"data":[{"id":"seer","architecture":{"input_modalities":["text","image"]}}]}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	pc := ProviderConfig{Name: "imgtest-" + t.Name(), BaseURL: srv.URL, APIKey: "k"}

	p, err := pc.NewProvider("seer")
	if err != nil {
		t.Fatal(err)
	}
	send := func() string {
		req := agent.Request{Model: "seer", Messages: []agent.Message{&agent.UserMessage{Content: agent.UserContent{Blocks: []agent.Content{
			&agent.TextContent{Text: "look"}, &agent.ImageContent{Data: "iVBORw0K", MimeType: "image/png"},
		}}}}}
		for range p.Stream(context.Background(), req) {
		}
		mu.Lock()
		defer mu.Unlock()
		return bodies[len(bodies)-1]
	}
	if strings.Contains(send(), "image_url") {
		t.Fatal("an image was sent before anything said the model takes them")
	}
	if _, err := pc.FetchModelInfo(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(send(), "image_url") {
		t.Error("no image sent once the model list said the model takes them")
	}
}
