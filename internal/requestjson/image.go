package requestjson

// HasImageGenerationTool reports whether a decoded JSON request carries an
// "image_generation" tool anywhere in its tree.
func HasImageGenerationTool(v any) bool {
	switch x := v.(type) {
	case map[string]any:
		if typ, _ := x["type"].(string); typ == "image_generation" {
			return true
		}
		for _, child := range x {
			if HasImageGenerationTool(child) {
				return true
			}
		}
	case []any:
		for _, child := range x {
			if HasImageGenerationTool(child) {
				return true
			}
		}
	}
	return false
}
