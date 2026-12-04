package llm

import "testing"

func TestOpenAIContentIncludesImage(t *testing.T) {
	content := openAIContent(Message{
		Role: "user", Content: "look",
		Images: []Image{{MIME: "image/png", Data: "abc"}},
	})
	parts, ok := content.([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("content = %#v", content)
	}
	image, ok := parts[1].(map[string]any)
	if !ok || image["type"] != "image_url" {
		t.Fatalf("image part = %#v", parts[1])
	}
}

func TestAnthropicContentIncludesImage(t *testing.T) {
	blocks := anthropicContentBlocks(Message{
		Role: "user", Content: "look",
		Images: []Image{{MIME: "image/png", Data: "abc"}},
	})
	if len(blocks) != 2 || blocks[1].Type != "image" {
		t.Fatalf("blocks = %+v", blocks)
	}
	source, ok := blocks[1].Source.(map[string]any)
	if !ok || source["type"] != "base64" || source["media_type"] != "image/png" {
		t.Fatalf("source = %#v", blocks[1].Source)
	}
}
