package agent

import "context"

// EmbedRequest asks for one vector per Input text.
type EmbedRequest struct {
	Model string
	Input []string
	// Dimensions shortens the vectors, on models that support it; 0 keeps
	// the model's own size.
	Dimensions int
}

// EmbedResult holds the vectors in Input's order.
type EmbedResult struct {
	Model   string // as the endpoint reports it
	Vectors [][]float32
	Usage   Usage
}

// Embedder turns text into vectors. Like a Decider, it does not stream: a
// failed call is an error.
type Embedder interface {
	Embed(ctx context.Context, req EmbedRequest) (*EmbedResult, error)
}
