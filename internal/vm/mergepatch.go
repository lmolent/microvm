package vm

import (
	"encoding/json"
	"fmt"
)

// mergeJSONPatch applies an RFC 7396 JSON Merge Patch to base and
// returns the patched document. Both inputs accept JSONC comments.
// A null value in the patch deletes the key; nested objects merge
// recursively; arrays and scalars replace.
func mergeJSONPatch(base, patch []byte) ([]byte, error) {
	var baseDoc any
	if err := json.Unmarshal(stripJSONC(base), &baseDoc); err != nil {
		return nil, fmt.Errorf("merge patch base is not valid JSON: %w", err)
	}
	var patchDoc any
	if err := json.Unmarshal(stripJSONC(patch), &patchDoc); err != nil {
		return nil, fmt.Errorf("merge patch is not valid JSON: %w", err)
	}
	merged := applyMergePatch(baseDoc, patchDoc)
	out, err := json.MarshalIndent(merged, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

func applyMergePatch(base, patch any) any {
	patchObj, isObj := patch.(map[string]any)
	if !isObj {
		return patch
	}
	baseObj, _ := base.(map[string]any)
	if baseObj == nil {
		baseObj = map[string]any{}
	}
	for k, v := range patchObj {
		if v == nil {
			delete(baseObj, k)
			continue
		}
		baseObj[k] = applyMergePatch(baseObj[k], v)
	}
	return baseObj
}

// stripJSONC removes // line and /* block */ comments outside strings.
func stripJSONC(data []byte) []byte {
	var out []byte
	inStr := false
	for i := 0; i < len(data); i++ {
		c := data[i]
		if inStr {
			out = append(out, c)
			if c == '\\' && i+1 < len(data) {
				i++
				out = append(out, data[i])
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch {
		case c == '"':
			inStr = true
			out = append(out, c)
		case c == '/' && i+1 < len(data) && data[i+1] == '/':
			for i+1 < len(data) && data[i+1] != '\n' {
				i++
			}
			out = append(out, '\n')
		case c == '/' && i+1 < len(data) && data[i+1] == '*':
			i += 2
			for i+1 < len(data) && !(data[i] == '*' && data[i+1] == '/') {
				i++
			}
			i++ // consume the closing '/'
		default:
			out = append(out, c)
		}
	}
	return out
}
