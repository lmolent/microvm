package vm

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestMergeJSONPatchRFC7396(t *testing.T) {
	cases := []struct {
		name, base, patch, want string
	}{
		{"nested merge", `{"a":{"b":1,"c":2}}`, `{"a":{"b":9}}`, `{"a":{"b":9,"c":2}}`},
		{"null deletes", `{"a":1,"b":2}`, `{"a":null}`, `{"b":2}`},
		{"array replaces", `{"a":[1,2]}`, `{"a":[3]}`, `{"a":[3]}`},
		{"new key", `{}`, `{"x":"y"}`, `{"x":"y"}`},
		{"scalar replaces object", `{"a":{"b":1}}`, `{"a":5}`, `{"a":5}`},
		{"jsonc comments", `{"a":1} // comment`, `/* block */ {"b": 2}`, `{"a":1,"b":2}`},
		{"string with // preserved", `{"u":"http://x"}`, `{"v":"a//b"}`, `{"u":"http://x","v":"a//b"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := mergeJSONPatch([]byte(c.base), []byte(c.patch))
			if err != nil {
				t.Fatal(err)
			}
			var gv, wv any
			if err := json.Unmarshal(got, &gv); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(c.want), &wv); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gv, wv) {
				t.Fatalf("merge = %s, want %s", got, c.want)
			}
		})
	}
	if _, err := mergeJSONPatch([]byte(`not json`), []byte(`{}`)); err == nil {
		t.Fatal("invalid base JSON accepted")
	}
}
