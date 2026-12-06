package coding

import (
	"fmt"
	"os"
	"slices"
	"testing"
)

// The amazon-bedrock preset reads a Bedrock API key and finds its endpoint
// from the region setting, then AWS_REGION, then AWS_DEFAULT_REGION; a
// baseUrl wins over all of them. Its key never reaches model-run commands.
func TestBedrockProvider(t *testing.T) {
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	pc := (&Settings{}).ProviderConfigs()["amazon-bedrock"]
	if pc.API != "bedrock-converse-stream" || pc.APIKeyEnv != "AWS_BEARER_TOKEN_BEDROCK" {
		t.Fatalf("preset = %+v", pc)
	}
	if got := pc.BedrockBaseURL(); got != "https://bedrock-runtime.us-east-1.amazonaws.com" {
		t.Errorf("default = %s", got)
	}
	t.Setenv("AWS_DEFAULT_REGION", "eu-west-1")
	if got := pc.BedrockBaseURL(); got != "https://bedrock-runtime.eu-west-1.amazonaws.com" {
		t.Errorf("AWS_DEFAULT_REGION = %s", got)
	}
	t.Setenv("AWS_REGION", "us-west-2")
	if got := pc.BedrockBaseURL(); got != "https://bedrock-runtime.us-west-2.amazonaws.com" {
		t.Errorf("AWS_REGION = %s", got)
	}
	settings := &Settings{Providers: map[string]ProviderConfig{"amazon-bedrock": {Region: "us-east-2"}}}
	pc = settings.ProviderConfigs()["amazon-bedrock"]
	if got := pc.BedrockBaseURL(); got != "https://bedrock-runtime.us-east-2.amazonaws.com" {
		t.Errorf("region setting = %s", got)
	}
	pc.BaseURL = "https://vpce.example/bedrock"
	if got := pc.BedrockBaseURL(); got != pc.BaseURL {
		t.Errorf("baseUrl = %s", got)
	}

	if _, err := pc.NewProvider("us.anthropic.claude-haiku-5-5-v1:0"); err == nil {
		t.Error("a provider without its key")
	}
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "k")
	p, err := pc.NewProvider("us.anthropic.claude-haiku-5-5-v1:0")
	if err != nil || fmt.Sprintf("%T", p) != "*bedrock.Provider" {
		t.Fatalf("provider = %T, %v", p, err)
	}
	if !slices.Contains(settings.ToolOptions().HideEnv, "AWS_BEARER_TOKEN_BEDROCK") {
		t.Error("the Bedrock key is not withheld from commands")
	}
}

// TestLiveBedrock calls Bedrock for real, for `go tool task live`. It needs
// MALACHI_LIVE=1, AWS_BEARER_TOKEN_BEDROCK, a model in
// MALACHI_LIVE_BEDROCK_MODEL (such as an inference profile id) and a region
// in AWS_REGION.
func TestLiveBedrock(t *testing.T) {
	model := os.Getenv("MALACHI_LIVE_BEDROCK_MODEL")
	if os.Getenv("MALACHI_LIVE") == "" || os.Getenv("AWS_BEARER_TOKEN_BEDROCK") == "" || model == "" {
		t.Skip("set MALACHI_LIVE=1, AWS_BEARER_TOKEN_BEDROCK and MALACHI_LIVE_BEDROCK_MODEL to call Bedrock")
	}
	liveToolTurn(t, t.TempDir(), "amazon-bedrock/"+model, "low")
}
