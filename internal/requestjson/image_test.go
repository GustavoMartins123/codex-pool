package requestjson

import (
	"encoding/json"
	"testing"
)

func TestHasImageGenerationTool(t *testing.T) {
	t.Parallel()

	decode := func(body string) any {
		var obj any
		if err := json.Unmarshal([]byte(body), &obj); err != nil {
			t.Fatal(err)
		}
		return obj
	}
	if !HasImageGenerationTool(decode(`{"model":"gpt-5.4","tools":[{"type":"image_generation"}]}`)) {
		t.Fatal("expected image_generation tool to be detected")
	}
	if HasImageGenerationTool(decode(`{"tools":[{"type":"function"}]}`)) {
		t.Fatal("did not expect function tool to be detected as image generation")
	}
}
