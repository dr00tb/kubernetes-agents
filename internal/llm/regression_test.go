package llm

import (
	"strings"
	"testing"
)

func TestUnsupportedImagesBecomeText(t *testing.T) {
	parts := []Part{
		TextPart("text"),
		ImagePart("image/tiff", "abc"),
		ImagePart("image/png", ""),
	}
	got := openAIUserContent(parts)
	s, ok := got.(string)
	if !ok || !strings.Contains(s, "image omitted") || !strings.Contains(s, "text") {
		t.Fatalf("openai user content = %#v", got)
	}
	blocks := anthropicContentBlocks(parts)
	if len(blocks) != 3 {
		t.Fatalf("anthropic blocks = %#v", blocks)
	}
	for _, b := range blocks {
		if _, isImage := b.(anthropicImageBlock); isImage {
			t.Fatalf("unsupported image block leaked: %#v", blocks)
		}
	}
	toolBlocks := anthropicToolResultContent([]Part{ImagePart("image/png", "abc")}, true)
	if len(toolBlocks) != 1 {
		t.Fatalf("error tool result blocks = %#v", toolBlocks)
	}
	if _, isImage := toolBlocks[0].(anthropicImageBlock); isImage {
		t.Fatalf("image leaked into error tool result: %#v", toolBlocks)
	}
	if text, _ := toolBlocks[0].(anthropicTextBlock); text.Type != "text" || text.Text == "" {
		t.Fatalf("error tool result should be non-empty text: %#v", toolBlocks[0])
	}
	text, imgs := openAIToolResultContent(parts)
	if len(imgs) != 0 || !strings.Contains(text, "image omitted") {
		t.Fatalf("openai tool result = %q %#v", text, imgs)
	}
}
