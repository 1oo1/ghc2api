package copilot

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func samplingService(t *testing.T, reply func(http.ResponseWriter, string)) *Service {
	t.Helper()
	client := syncClient(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/copilot_internal/v2/token":
			testSession(w, "", time.Now().Add(time.Hour))
		case "/models":
			var entries []string
			for _, model := range []string{"gpt-6-luna", "gpt-5-chat-latest", "o4-mini", "gpt-4.1", "gpt-10", "claude-4"} {
				efforts := `["low","high"]`
				if model == "gpt-6-luna" {
					efforts = `["none","low","high"]`
				}
				entries = append(entries, fmt.Sprintf(`{"id":%q,"model_picker_enabled":true,"capabilities":{"type":"chat","supports":{"reasoning_effort":%s}},"supported_endpoints":["/chat/completions","/responses","/v1/messages"]}`, model, efforts))
			}
			fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(entries, ","))
		default:
			body, _ := io.ReadAll(r.Body)
			reply(w, string(body))
		}
	})
	return testService(t, Config{APIKey: testAPIKey, Token: "test-sampling", Client: client})
}

func TestReasoningSampling(t *testing.T) {
	for _, tc := range []struct {
		model, path, effort string
		drop                bool
	}{
		{"gpt-6-luna", "/chat/completions", `,"reasoning_effort":"medium"`, true},
		{"gpt-6-luna", "/chat/completions", `,"reasoning":{"effort":"high"}`, true},
		{"gpt-6-luna", "/chat/completions", `,"output_config":{"effort":"low"}`, true},
		{"gpt-6-luna", "/chat/completions", `,"reasoning_effort":"none","reasoning":{"effort":"high"}`, false},
		{"gpt-6-luna", "/responses", `,"reasoning":{"effort":"medium"}`, true},
		{"gpt-6-luna", "/responses", `,"reasoning":{"effort":"none"},"input":[{"type":"configuration_update","reasoning":{"effort":"high"}}]`, true},
		{"gpt-6-luna", "/responses", `,"input":[{"type":"configuration_update","reasoning":{"effort":"high"}}]`, false},
		{"gpt-6-luna", "/responses", "", false},
		{"gpt-10", "/responses", `,"reasoning":{"effort":"None"}`, false},
		{"o4-mini", "/chat/completions", "", true},
		{"gpt-5-chat-latest", "/chat/completions", `,"reasoning_effort":"high"`, false},
		{"gpt-6-luna", "/v1/messages", `,"output_config":{"effort":"high"}`, false},
		{"gpt-4.1", "/responses", "", false},
	} {
		t.Run(tc.model+tc.path, func(t *testing.T) {
			in := fmt.Sprintf(`{"model":%q,"temperature":0.2,"top_p":0.9,"metadata":{"temperature":1.20,"n":9007199254740993}%s}`, tc.model, tc.effort)
			var sent string
			s := samplingService(t, func(w http.ResponseWriter, body string) { sent = body })
			w := testRequest(s, "POST", tc.path, in)
			if w.Code != 200 || !strings.Contains(sent, `"metadata":{"temperature":1.20,"n":9007199254740993}`) ||
				(tc.drop && (syncJSONAt(sent, "temperature") != "" || syncJSONAt(sent, "top_p") != "")) || (!tc.drop && sent != in) {
				t.Errorf("drop=%v 输入 %s 上游收到 %s，状态 %d", tc.drop, in, sent, w.Code)
			}
		})
	}
}

func TestSamplingRefusalRetry(t *testing.T) {
	const refused = `{"error":{"message":"Unsupported parameter: 'temperature' is not supported with this model."}}`
	const request = `{"model":"gpt-6-luna","temperature":0.2,"top_p":0.9}`
	var sent []string
	s := samplingService(t, func(w http.ResponseWriter, body string) {
		sent = append(sent, body)
		if len(sent) == 1 {
			w.WriteHeader(400)
			io.WriteString(w, refused)
			return
		}
		io.WriteString(w, `{"ok":true}`)
	})
	for i, body := range []string{request, request, strings.TrimSuffix(request, "}") + `,"reasoning":{"effort":"none"}}`, strings.Replace(request, "gpt-6-luna", "gpt-4.1", 1)} {
		path := "/responses"
		if i == 0 {
			path = "/chat/completions"
		}
		w := testRequest(s, "POST", path, body)
		if w.Code != 200 || w.Body.String() != `{"ok":true}` {
			t.Errorf("轮次 %d 回复 %d %s", i, w.Code, w.Body)
		}
	}
	if len(sent) != 5 || sent[0] != request || sent[1] != `{"model":"gpt-6-luna"}` || sent[2] != sent[1] || syncJSONAt(sent[3], "temperature") == "" || syncJSONAt(sent[4], "temperature") == "" {
		t.Errorf("预期仅同账号、模型及推理档位复用拒绝，得到 %v", sent)
	}
}

func TestSamplingRefusalScope(t *testing.T) {
	const request = `{"model":"claude-4","temperature":1.5,"top_p":0.9}`
	for _, tc := range []struct {
		status       int
		field, reply string
	}{
		{422, "top_p", `{"error":{"code":"unsupported_parameter","param":"top_p"}}`},
		{400, "temperature", `{"error":{"code":"unsupported_value","param":"temperature","message":"Unsupported value: 'temperature' does not support 1.5 with this model. Only the default (1) value is supported."}}`},
		{400, "", `{"error":{"message":"'1.5' is not supported for 'temperature' on this model."}}`},
		{400, "", `{"error":{"message":"Unsupported value: 'temperature' does not support 1.5 with this model."}}`},
		{400, "", `{"error":{"message":"Unsupported value: 'temperature' does not support 1.5; request payload: {\"text\":\"only the default\"}"}}`},
		{422, "top_p", `{"error":{"message":"Unsupported parameter: 'top_p'; request body: {\"temperature\":1.5}"}}`},
		{400, "", `{"error":{"param":"tools","message":"Unsupported parameter: 'temperature'"}}`},
		{400, "", `{"error":{"code":"model_not_supported","message":"Unsupported parameter: 'temperature'"}}`},
		{400, "", `{"error":{"message":"Unsupported parameter: 'temperature' is not supported in 'tools[0]'."}}`},
		{400, "", `{"error":{"message":"Unsupported parameter: 'store' is not supported with this model."}}`},
		{400, "", `{"error":{"message":"Unsupported parameter: 'temperature' at 'tools[0]'"}}`},
		{400, "", `{"error":{"message":"invalid request body"},"input":{"message":"Unsupported parameter: 'top_p'"}}`},
		{429, "", `{"error":{"message":"Unsupported parameter: 'top_p'"}}`},
	} {
		var sent []string
		s := samplingService(t, func(w http.ResponseWriter, body string) {
			sent = append(sent, body)
			w.WriteHeader(tc.status)
			io.WriteString(w, tc.reply)
		})
		w := testRequest(s, "POST", "/v1/messages", request)
		if w.Code != tc.status || w.Body.String() != tc.reply || len(sent) == 0 || sent[0] != request {
			t.Errorf("应透传最终响应，得到 %d %s，发送 %v", w.Code, w.Body, sent)
		}
		if tc.field == "" {
			if len(sent) != 1 {
				t.Errorf("不应重试 %s，发送 %v", tc.reply, sent)
			}
		} else if len(sent) != 2 || syncJSONAt(sent[1], tc.field) != "" || (syncJSONAt(sent[1], "temperature") == "" && syncJSONAt(sent[1], "top_p") == "") {
			t.Errorf("应只去掉 %s 并重试一次，发送 %v", tc.field, sent)
		}
	}
}

func TestSamplingLegacyModelCache(t *testing.T) {
	s := new(Service)
	s.storeModels(modelList{Data: []json.RawMessage{
		json.RawMessage(`{"id":"gpt-6-luna","capabilities":{"supports":{"reasoning_effort":["low","none"]}}}`),
		json.RawMessage(`{"id":"gpt-5","capabilities":{"supports":{"reasoning_effort":true}}}`),
	}})
	if !s.models.ReasoningNone["gpt-6-luna"] || s.models.ReasoningNone["gpt-5"] {
		t.Fatal(s.models.ReasoningNone)
	}
	if listed, known := s.modelAvailability("gpt-5"); !known || !listed {
		t.Error("异常能力元数据不应使模型消失")
	}
}

func TestSamplingRemembersOnlySuccess(t *testing.T) {
	const request = `{"model":"claude-4","temperature":0.2}`
	var sent []string
	s := samplingService(t, func(w http.ResponseWriter, body string) {
		sent = append(sent, body)
		if len(sent) == 1 {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":{"message":"Unsupported parameter: 'temperature'"}}`)
		} else if len(sent) == 2 {
			w.WriteHeader(500)
		}
	})
	w := testRequest(s, "POST", "/v1/messages", request)
	w2 := testRequest(s, "POST", "/v1/messages", request)
	if w.Code != 500 || w2.Code != 200 || len(sent) != 3 || sent[2] != request {
		t.Errorf("失败重试不应记入后续请求 %v", sent)
	}
}

func TestSamplingSeparateRefusals(t *testing.T) {
	const request = `{"model":"claude-4","temperature":0,"top_p":0.5}`
	var sent []string
	s := samplingService(t, func(w http.ResponseWriter, body string) {
		sent = append(sent, body)
		for _, key := range []string{"temperature", "top_p"} {
			if syncJSONAt(body, key) != "" {
				w.WriteHeader(400)
				fmt.Fprintf(w, "{\"error\":{\"message\":\"\x60%s\x60 is deprecated for this model. (tid: 20261010)\"}}", key)
				return
			}
		}
	})
	for range 2 {
		testRequest(s, "POST", "/v1/messages", request)
	}
	if len(sent) != 4 || sent[1] != `{"model":"claude-4","top_p":0.5}` || sent[2] != `{"model":"claude-4"}` || sent[2] != sent[3] {
		t.Errorf("应逐项移除并在成功后记住，得到 %v", sent)
	}
}

func TestSamplingAndStaleItemRetry(t *testing.T) {
	const request = `{"model":"gpt-4.1","temperature":0.2,"input":[{"type":"reasoning","id":"rs_old"},{"role":"user","content":"test"}]}`
	for _, staleFirst := range []bool{false, true} {
		var sent []string
		s := samplingService(t, func(w http.ResponseWriter, body string) {
			sent = append(sent, body)
			switch {
			case len(sent) == 3:
				io.WriteString(w, `{"ok":true}`)
			case (len(sent) == 1) == staleFirst:
				w.WriteHeader(401)
				io.WriteString(w, `{"error":{"message":"input item does not belong to this connection"}}`)
			default:
				w.WriteHeader(400)
				io.WriteString(w, `{"error":{"message":"Unsupported parameter: 'temperature' is not supported with this model."}}`)
			}
		})
		w := testRequest(s, "POST", "/responses", request)
		if w.Code != 200 || len(sent) != 3 || strings.Contains(sent[2], "temperature") || strings.Contains(sent[2], "rs_old") || !strings.Contains(sent[2], "test") {
			t.Errorf("失效项先拒绝=%t，得到 %d %s，发送 %v", staleFirst, w.Code, w.Body, sent)
		}
	}
}
