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
		{"o4-mini", "/chat/completions", `,"reasoning_effort":"none","thinking":false`, false},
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

func TestSamplingDeprecatedTogether(t *testing.T) {
	const request = `{"model":"claude-4","temperature":0,"top_p":0.5,"top_k":10,"presence_penalty":0.1}`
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
	if len(sent) != 3 || sent[1] != `{"model":"claude-4","presence_penalty":0.1}` || sent[2] != sent[1] {
		t.Errorf("应同时移除废弃的三项并在成功后记住，得到 %v", sent)
	}
}

func TestSamplingNewFieldsAndThinking(t *testing.T) {
	const base = `{"model":"claude-4","top_k":30,"presence_penalty":1,"frequency_penalty":0.1`
	const off = base + `,"thinking":{"type":"disabled"}}`
	var sent []string
	s := samplingService(t, func(w http.ResponseWriter, body string) {
		sent = append(sent, body)
		if len(sent) <= 3 {
			w.WriteHeader(422)
			fmt.Fprintf(w, `{"error":{"code":"unsupported_parameter","param":%q}}`, []string{"top_k", "presence_penalty", "frequency_penalty"}[len(sent)-1])
		}
	})
	for _, body := range []string{off, off, base + `,"thinking":{"type":"enabled"}}`, base + "}"} {
		if w := testRequest(s, "POST", "/v1/messages", body); w.Code != 200 {
			t.Fatalf("采样参数重试失败 %d %s", w.Code, w.Body)
		}
	}
	if len(sent) != 7 || !strings.Contains(sent[1], "presence_penalty") || strings.Contains(sent[2], "presence_penalty") ||
		sent[3] != `{"model":"claude-4","thinking":{"type":"disabled"}}` || sent[4] != sent[3] ||
		!strings.Contains(sent[5], "top_k") || !strings.Contains(sent[6], "top_k") {
		t.Fatalf("逐项移除，思考状态应隔离，得到 %v", sent)
	}
}

func TestSamplingFixedValue(t *testing.T) {
	const req = `{"model":"claude-4","thinking":{"type":"disabled"},"metadata":{"temperature":1.20}}`
	const fixed = `{"error":{"message":"invalid temperature: only 0.6 is allowed for this model"}}`
	var sent []string
	s := samplingService(t, func(w http.ResponseWriter, body string) {
		sent = append(sent, body)
		if len(sent) == 1 {
			w.WriteHeader(400)
			io.WriteString(w, fixed)
		}
	})
	for _, body := range []string{req, req, strings.Replace(req, "disabled", "enabled", 1)} {
		testRequest(s, "POST", "/v1/messages", body)
	}
	testRequest(s, "POST", "/chat/completions", req)
	if len(sent) != 5 || sent[0] != req || syncJSONAt(sent[1], "temperature") != "0.6" || sent[2] != sent[1] ||
		syncJSONAt(sent[1], "metadata", "temperature") != "1.20" || syncJSONAt(sent[3], "temperature") != "" || sent[4] != req {
		t.Fatalf("缺省被拒后应仅对同协议和思考状态补值，得到 %v", sent)
	}
}

func TestSamplingFixedValueOptionalAndInvalid(t *testing.T) {
	const req = `{"model":"gpt-4.1","top_p":0.1}`
	const absent = `{"model":"gpt-4.1"}`
	for _, tc := range []struct{ msg, want string }{
		{"Volcengine Ark: \x60top_p\x60 only 0.95 is allowed for this model Request id: 123", "0.95"},
		{"invalid topP: only 1 is allowed for this model", "1"},
		{"invalid top_p: only 1.5 is allowed for this model", ""},
		{"invalid top_p: only 0.1 is allowed for this model", ""},
		{"invalid top_p: only 0 to 1 is allowed", ""},
		{"invalid top_p: only 0.5 is allowed, only when thinking is on", ""},
		{"bad request; request body: {\"x\":\"top_p only 1 is allowed\"}", ""},
		{"tools[0].top_p only 1 is allowed", ""},
	} {
		t.Run(tc.msg, func(t *testing.T) {
			var sent []string
			s := samplingService(t, func(w http.ResponseWriter, body string) {
				sent = append(sent, body)
				if len(sent) == 1 {
					w.WriteHeader(422)
					fmt.Fprintf(w, `{"error":{"message":%q}}`, tc.msg)
				}
			})
			for _, body := range []string{req, req, absent} {
				testRequest(s, "POST", "/responses", body)
			}
			if tc.want == "" {
				if len(sent) != 3 || sent[1] != req {
					t.Errorf("误改写 %v", sent)
				}
			} else if len(sent) != 4 || syncJSONAt(sent[1], "top_p") != tc.want || sent[2] != sent[1] || sent[3] != absent {
				t.Errorf("固定值应只替换客户端指定的字段，得到 %v", sent)
			}
		})
	}
}

func TestSamplingFixedRefusedTwice(t *testing.T) {
	const first = `{"error":{"message":"top_k only 3 is allowed"}}`
	var sent []string
	s := samplingService(t, func(w http.ResponseWriter, body string) {
		sent = append(sent, body)
		w.WriteHeader(400)
		if len(sent) == 1 {
			io.WriteString(w, first)
		} else {
			io.WriteString(w, `{"error":{"message":"top_k only 4 is allowed"}}`)
		}
	})
	w := testRequest(s, "POST", "/responses", `{"model":"gpt-4.1","top_k":20}`)
	if w.Code != 400 || w.Body.String() != first || len(sent) != 2 || syncJSONAt(sent[1], "top_k") != "3" {
		t.Errorf("同一字段只能试一个固定值，仍失败时应保留原拒绝，得到 %v %s", sent, w.Body)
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

func TestFixedSamplingChanges(t *testing.T) {
	const req = `{"model":"gpt-4.1","temperature":0.3}`
	const ranged = `{"error":{"message":"temperature must be between 0.2 and 0.5"}}`
	const first = `{"error":{"message":"bad_response_status_code: {\"error\":{\"message\":\"invalid temperature: only 0.7 is allowed for this model\"}}"}}`
	var sent []string
	s := samplingService(t, func(w http.ResponseWriter, body string) {
		sent = append(sent, syncJSONAt(body, "temperature"))
		switch len(sent) {
		case 1:
			w.WriteHeader(400)
			io.WriteString(w, first)
		case 3:
			w.WriteHeader(422)
			io.WriteString(w, ranged)
		}
	})
	for range 3 {
		w := testRequest(s, "POST", "/responses", req)
		if w.Code != 200 {
			t.Fatalf("恢复原值失败 %d %s", w.Code, w.Body)
		}
	}
	if strings.Join(sent, ",") != "0.3,0.7,0.7,0.3,0.3" {
		t.Fatal(sent)
	}
}

func TestFixedSamplingKeepsFirstError(t *testing.T) {
	const first = `{"error":{"message":"temperature only 0.6 is allowed"}}`
	for _, network := range []bool{true, false} {
		n := 0
		s := new(Service)
		body := []byte(`{"model":"gpt-4.1","temperature":0.3}`)
		send := s.samplingSender("gpt-4.1", "/chat/completions", modelList{}, body, func([]byte) (*http.Response, error) {
			n++
			msg := first
			if n == 2 {
				if network {
					return nil, io.ErrUnexpectedEOF
				}
				msg = `{"error":{"message":"temperature must be between 0.2 and 0.5"}}`
			}
			return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(msg))}, nil
		})
		res, err := send(body)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if n != 2 || string(got) != first {
			t.Fatalf("应保留初次拒绝，得到 %s", got)
		}
	}
}
