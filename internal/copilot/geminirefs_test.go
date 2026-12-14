package copilot

import (
	"fmt"
	"strings"
	"testing"
)

func TestGeminiRequiredRefLoops(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"required", `{"type":"object","properties":{"a":{"type":"number"},"next":{"$ref":"#"}},"required":["next","a"]}`,
			`{"type":"object","properties":{"a":{"type":"number"},"next":{"$ref":"#"}},"required":["a"]}`},
		{"list", `{"type":"array","items":{"$ref":"#"},"minItems":1}`,
			`{"type":"array","items":{"$ref":"#"}}`},
		{"duplicateRequired", `{"properties":{"next":{"$ref":"#"}},"required":["next","next"]}`,
			`{"properties":{"next":{"$ref":"#"}}}`},
		{"explicitNonNullable", `{"properties":{"next":{"type":["object","null"],"nullable":false,"$ref":"#"}},"required":["next"]}`,
			`{"properties":{"next":{"type":["object","null"],"nullable":false,"$ref":"#"}}}`},
		{"preserveTarget", `{"type":"object","properties":{"p":{"$ref":"#/additionalProperties"}},"additionalProperties":{"$ref":"#"}}`,
			`{"type":"object","properties":{"p":{"$ref":"#/additionalProperties"}},"additionalProperties":{}}`},
		{"nested", `{"type":"object","$defs":{"x/y":{"type":"object","additionalProperties":{"$ref":"#/$defs/x~1y"}}}}`,
			`{"type":"object","$defs":{"x/y":{"type":"object"}}}`},
		{"patterns", `{"type":"object","patternProperties":{"x":{"$ref":"#"},"n":{"type":"number"}}}`,
			`{"type":"object","patternProperties":{"n":{"type":"number"}}}`},
		{"refOnly", `{"type":"object","$defs":{"x":{"allOf":[{"$ref":"#/$defs/x","description":"again"}]}}}`,
			`{"type":"object","$defs":{"x":{"allOf":[{"description":"again"}]}}}`},
		{"leastChange", `{"type":"object","properties":{"rows":{"type":"array","items":{"$ref":"#"},"minItems":2}},"required":["rows"]}`,
			`{"type":"object","properties":{"rows":{"type":"array","items":{"$ref":"#"},"minItems":2}}}`},
		{"valid", `{"properties":{"opt":{"$ref":"#"},"maybe":{"nullable":true,"$ref":"#"},"list":{"items":{"$ref":"#"}}},"required":["maybe","list"],"examples":[{"$ref":"#"}]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := geminiOneToolBody(tc.input)
			if tc.want == "" {
				tc.want = tc.input
			}
			out := geminiToolRefLoops([]byte(in))
			assertSameJSON(t, out, geminiOneToolBody(tc.want))
			if again := geminiToolRefLoops(out); string(again) != string(out) {
				t.Error("重复处理不应再改写")
			}
		})
	}
}

func TestGeminiRefLoopBudget(t *testing.T) {
	root := parseJSONTree([]byte(`{"$defs":{"a":{"$ref":"#/$defs/a"},"b":{"$ref":"#/$defs/b"}}}`))
	for budget := 1; budget < 18; budget++ {
		remaining := budget
		fixed := breakGeminiLoops(root, &remaining)
		if fixed != nil && (remaining < 0 || strings.Contains(string(fixed), "$ref")) {
			t.Errorf("工作量上限 %d，出现部分改写 %s", budget, fixed)
		}
	}
}

func TestGeminiRefLoopManyIndependentDefs(t *testing.T) {
	var names []string
	for i := range 1000 {
		names = append(names, fmt.Sprintf(`"x%d":{"type":"object","additionalProperties":{"$ref":"#/$defs/x%d"}}`, i, i))
	}
	out := geminiToolRefLoops([]byte(geminiOneToolBody(`{"type":"object","$defs":{` + strings.Join(names, ",") + `}}`)))
	if strings.Contains(string(out), `"$ref"`) {
		t.Fatal("独立循环应分别解除")
	}
}
