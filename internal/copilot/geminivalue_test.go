package copilot

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestGeminiFreeValuesRoundTrip(t *testing.T) {
	const schema = `{"type":"object","properties":{
		"args":{"title":"Args","description":"MCP input","examples":[{}]},
		"values":{"type":"array","items":{}},
		"fixed":{"default":"{}"},"object":{"type":"object"}
	}}`
	const client = `{"args":{"big":9007199254740993},"values":[null,true,1.20,[],"42","hi"],"fixed":"{}","object":"[]"}`
	const wire = `{"args":"{\"big\":9007199254740993}","values":["null","true","1.20","[]","\"42\"","\"hi\""],"fixed":"{}","object":"[]"}`
	for _, stream := range []bool{false, true} {
		body := fmt.Sprintf(`{"model":%q,"stream":%t,"messages":[{"role":"assistant","tool_calls":[%s]}],"tools":[%s]}`, imageCapModel, stream, syncGeminiCall("run", client), geminiFn("run", schema))
		s := syncService(t, func(w http.ResponseWriter, _ *http.Request, sent string) {
			props := syncJSONAt(sent, "tools", 0, "function", "parameters", "properties")
			if !strings.Contains(syncJSONString(syncJSONAt(props, "args", "description")), "JSON") ||
				syncJSONAt(props, "args", "title") != `"Args"` || !strings.Contains(syncJSONString(syncJSONAt(props, "args", "description")), "MCP input") {
				t.Errorf("应附带 JSON 文本提示及原始标题与描述，得到 %s", props)
			}
			if got := syncJSONString(syncJSONAt(sent, "messages", 0, "tool_calls", 0, "function", "arguments")); got != wire {
				t.Errorf("回放参数 %s，期望 %s", got, wire)
			}
			if !stream {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"choices":[{"message":{"tool_calls":[%s]}}]}`, syncGeminiCall("run", wire))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			for _, part := range []string{wire[:12], wire[12:]} {
				fmt.Fprint(w, syncSSEEvent("\n", fmt.Sprintf(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"run","arguments":%q}}]}}]}`, part)))
			}
			io.WriteString(w, syncSSEEvent("\n", `{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)+syncSSEEvent("\n", "[DONE]"))
		})
		w := testRequest(s, "POST", "/chat/completions", body)
		var got string
		if stream {
			for _, line := range strings.Split(w.Body.String(), "\n") {
				got += syncJSONString(syncJSONAt(strings.TrimPrefix(line, "data: "), "choices", 0, "delta", "tool_calls", 0, "function", "arguments"))
			}
		} else {
			got = syncJSONString(syncJSONAt(w.Body.String(), "choices", 0, "message", "tool_calls", 0, "function", "arguments"))
		}
		if w.Code != 200 || got != client {
			t.Errorf("stream=%t 参数 %s，期望 %s，返回 %d %s", stream, got, client, w.Code, w.Body)
		}
	}
}

func TestGeminiTypeLists(t *testing.T) {
	if !geminiModel("vendor/system.ai.Gemini-4-neon") || geminiModel("vendor.gemini-x/other") {
		t.Error("应按最后一段识别点分隔的 Gemini 模型名")
	}
	const schema = `{"type":"object","properties":{
		"label":{"type":["string","null"]},
		"score":{"type":["null","number"],"nullable":false},
		"list":{"type":["string","array"],"items":{"type":["boolean","null"]}},
		"type":{"type":["null"]},
		"v":{"type":["number","string"],"examples":[{"type":["string","null"]}]}
	},"not":{"type":["null","integer"]}}`
	const expected = `{"type":"object","properties":{
		"label":{"type":"string","nullable":true},
		"score":{"type":"number","nullable":false},
		"list":{"type":"array","items":{"type":"boolean","nullable":true}},
		"type":{"type":["null"]},
		"v":{"type":"number","examples":[{"type":["string","null"]}]}
	},"not":{"type":"integer","nullable":true}}`
	out := geminiToolTypes([]byte(geminiOneToolBody(schema)))
	assertSameJSON(t, []byte(syncJSONAt(string(out), "tools", 0, "function", "parameters")), expected)
}

func TestGeminiFreeTypedContainers(t *testing.T) {
	const schema = `{"type":["object","null"],"properties":{"values":{"type":["array","null"],"items":{}}}}`
	_, tools := geminiFreeRequest([]byte(`{"tools":[` + geminiFn("run", schema) + `]}`))
	got, ok := geminiArguments(`{"values":["42","true"]}`, tools["run"], false)
	if !ok || got != `{"values":[42,true]}` {
		t.Fatal(got)
	}
}

func TestGeminiFreeLargeArray(t *testing.T) {
	const schema = `{"properties":{"values":{"type":"array","items":{}}}}`
	_, tools := geminiFreeRequest([]byte(`{"tools":[` + geminiFn("run", schema) + `]}`))
	raw := `{"values":[` + strings.Repeat("1,", 10000) + `2]}`
	want := `{"values":[` + strings.Repeat(`"1",`, 10000) + `"2"]}`
	allocs := testing.AllocsPerRun(3, func() {
		got, _ := geminiArguments(raw, tools["run"], true)
		if got != want {
			t.Fatal("数字数组回放不完整")
		}
	})
	if allocs > 100 {
		t.Errorf("数字数组回放不应逐项分配，得到 %.f 次分配", allocs)
	}
}
