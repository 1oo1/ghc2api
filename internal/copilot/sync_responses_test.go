package copilot

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

// magpie b4269236c：Pi 声明的是 custom，部分上游却把它作为 function_call 返回。
const syncCustomRequest = `{"model":"gpt-4.1","input":"go","tools":[
	{"type":"custom","name":"codemode","format":{"type":"grammar","syntax":"lark","definition":"start: /.+/"}},
	{"type":"function","name":"read","parameters":{"type":"object"}},
	{"type":"namespace","name":"tools","tools":[{"type":"custom","name":"patch"},{"type":"function","name":"run"}]}
]}`

func TestResponsesDeclaredCustomJSON(t *testing.T) {
	const unchanged = `{"type":"function_call","name":"read","arguments":"{\"path\":\"x\"}"},
		{"type":"function_call","name":"tools__run","arguments":"{}"},
		{"type":"function_call","name":"codemode","namespace":"elsewhere","arguments":"{}"},
		{"type":"custom_tool_call","name":"codemode","input":"native"}`
	const reply = `{"object":"response","output":[
		{"id":"fc_1","type":"function_call","name":"codemode","call_id":"c","arguments":"{\"code\":\"a\\nb\"}"},
		{"id":"fc_2","type":"function_call","name":"tools__patch","arguments":"{\"input\":\"abc\"}"},` + unchanged + `]}`
	const want = `{"object":"response","output":[
		{"id":"ctc_1","type":"custom_tool_call","name":"codemode","call_id":"c","input":"a\nb"},
		{"id":"ctc_2","type":"custom_tool_call","namespace":"tools","name":"patch","input":"abc"},` + unchanged + `]}`
	s, up := grokService(t, grokAlways(grokJSONReply(200, reply)))
	w := grokPost(t, s, "/responses", syncCustomRequest)
	if sent := up.sent("/responses"); len(sent) != 1 || string(sent[0]) != syncCustomRequest {
		t.Fatalf("非 Grok 请求发生了改写 %q", sent)
	}
	assertSameJSON(t, w.Body.Bytes(), want)
	if got := w.Header().Get("Content-Length"); got != strconv.Itoa(w.Body.Len()) {
		t.Errorf("还原后长度 %d，响应头 %s", w.Body.Len(), got)
	}
}

func TestResponsesDeclaredCustomSSE(t *testing.T) {
	const idx = `"output_index":0,`
	for _, tc := range []struct{ item, args string }{{idx, idx}, {"", ""}, {idx, ""}, {"", idx}, {idx, `"output_index":null,`}} {
		index := tc.item
		steps := []grokStep{
			{
				up:   itemIDEvent{"response.output_item.added", `{"type":"response.output_item.added",` + index + `"item":{"type":"function_call","id":"fc_1","name":"codemode","arguments":""}}`},
				want: itemIDEvent{"response.output_item.added", `{"type":"response.output_item.added",` + index + `"item":{"type":"custom_tool_call","id":"ctc_1","name":"codemode","input":""}}`},
			},
			{
				up:   itemIDEvent{"response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta",` + tc.args + `"item_id":"fc_1","delta":"{\"input\":\"a\\nb\"}"}`},
				want: itemIDEvent{"response.custom_tool_call_input.delta", `{"type":"response.custom_tool_call_input.delta",` + tc.args + `"item_id":"ctc_1","delta":"a\nb"}`},
			},
			{
				up:   itemIDEvent{"response.function_call_arguments.done", `{"type":"response.function_call_arguments.done",` + tc.args + `"item_id":"fc_1","arguments":"{\"input\":\"a\\nb\"}"}`},
				want: itemIDEvent{"response.custom_tool_call_input.done", `{"type":"response.custom_tool_call_input.done",` + tc.args + `"item_id":"ctc_1","input":"a\nb"}`},
			},
			{
				up:   itemIDEvent{"response.output_item.done", `{"type":"response.output_item.done",` + index + `"item":{"type":"function_call","id":"fc_1","name":"codemode","arguments":"{\"input\":\"a\\nb\"}"}}`},
				want: itemIDEvent{"response.output_item.done", `{"type":"response.output_item.done",` + index + `"item":{"type":"custom_tool_call","id":"ctc_1","name":"codemode","input":"a\nb"}}`},
			},
			{up: itemIDEvent{"response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta",` + index + `"item_id":"ctc_1","delta":"unrelated"}`}, same: true},
			{up: itemIDEvent{"response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"late"}`}, same: true},
			{
				up:   itemIDEvent{"response.completed", `{"type":"response.completed","response":{"output":[{"type":"function_call","id":"fc_1","name":"codemode","arguments":"{\"input\":\"a\\nb\"}"}]}}`},
				want: itemIDEvent{"response.completed", `{"type":"response.completed","response":{"output":[{"type":"custom_tool_call","id":"ctc_1","name":"codemode","input":"a\nb"}]}}`},
			},
		}
		stream := grokBuildSSE(grokUpstreamEvents(steps), "\r\n", true)
		reply := grokSSEReply(stream, 5)
		reply.headers = map[string]string{"Content-Length": strconv.Itoa(len(stream))}
		s, _ := grokService(t, grokAlways(reply))
		w := grokPost(t, s, "/v1/responses", syncCustomRequest)
		if w.Result().Header.Get("Content-Length") != "" {
			t.Error("工具事件长度会变化，不能复用原始长度")
		}
		assertGrokStream(t, steps, w.Body.String(), "\r\n", true)
	}
}

func TestResponsesCustomNameConflict(t *testing.T) {
	const reply = `{"object":"response","output":[{"type":"function_call","name":"tools__patch","arguments":"{\"input\":\"ok\"}"}]}`
	req := strings.Replace(syncCustomRequest, `"name":"read"`, `"name":"tools__patch"`, 1)
	s, _ := grokService(t, grokAlways(grokJSONReply(200, reply)))
	if w := grokPost(t, s, "/responses", req); w.Body.String() != reply {
		t.Errorf("与显式 function 同名时不能改写 %s", w.Body)
	}
}

func TestResponsesCustomSSEAlternateParameter(t *testing.T) {
	// code 只有在参数完整时才能确认为唯一参数。另一个索引的同名 id 不属于这次调用。
	steps := []grokStep{
		{
			up:   itemIDEvent{"response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_a","name":"codemode","type":"function_call"}}`},
			want: itemIDEvent{"response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"id":"ctc_a","name":"codemode","type":"custom_tool_call","input":""}}`},
		},
		{up: itemIDEvent{"response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"fc_a","delta":"untouched"}`}, same: true},
		{up: itemIDEvent{"response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_a","delta":"{\"code\":\"abc\"}"}`}, drop: true},
		{
			up:   itemIDEvent{"response.function_call_arguments.done", `{"type":"response.function_call_arguments.done","item_id":"fc_a","arguments":"{\"code\":\"abc\"}"}`},
			want: itemIDEvent{"response.custom_tool_call_input.done", `{"type":"response.custom_tool_call_input.done","item_id":"ctc_a","input":"abc"}`},
		},
	}
	stream := grokBuildSSE(grokUpstreamEvents(steps), "\n", true)
	s, _ := grokService(t, grokAlways(grokSSEReply(stream, 3)))
	w := grokPost(t, s, "/responses", syncCustomRequest)
	assertGrokStream(t, steps, w.Body.String(), "\n", true)
}

func TestResponsesEchoDoesNotTriggerRetryOrHideModel(t *testing.T) {
	const refusal = "requested model is not supported, encrypted content could not be verified"
	for _, reply := range []string{
		`{"error":{"message":"Bad input;\nREQUEST PAYLOAD:\n{\"input\":[{\"text\":\"` + refusal + `\"}]}"}}`,
		`{"error":{"message":"Bad input"},"requestBody":[{"text":"` + refusal + `"}]}`,
		`{"original_request_body":{"text":"` + refusal + `"},"error":{"message":"Bad input"}}`,
	} {
		var tries int
		s := syncService(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
			tries++
			w.WriteHeader(400)
			_, _ = io.WriteString(w, reply)
		})
		w := testRequest(s, "POST", "/responses", `{"model":"gpt-4.1","input":[{"id":"msg_1","role":"user","content":"`+refusal+`"}]}`)
		if tries != 1 || w.Code != 400 || w.Body.String() != reply || s.isRefused("gpt-4.1") {
			t.Errorf("回显触发了错误处理，发送 %d 次，隐藏 %t，响应 %d %s", tries, s.isRefused("gpt-4.1"), w.Code, w.Body)
		}
	}
}

func TestUpstreamSyncResponsesHistory(t *testing.T) {
	long := strings.Repeat("界", 21) + "xy"
	short := strings.Repeat("界", 21) + "x"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(long)))
	// 转义形式与字面形式应绑定到同一个解码后的 ID。
	history := fmt.Sprintf(`{"model":"gpt-4.1","input":[{"type":"other","id":"discard"},{"type":"function_call","id":"fc_old","call_id":%q,"name":"run","arguments":"{}"},{"type":"other"},{"type":"function_call_output","call_id":%q,"output":"ok"},{"type":"future","call_id":%q,"nested":{"call_id":%q}},{"type":"future","call_id":7}]}`,
		long, long, short, long)
	history = strings.Replace(history, long, strings.Repeat(`\u754c`, 21)+"xy", 1)
	initial := fmt.Sprintf(`{"model":"gpt-4.1","input":[{"type":"function_call","id":"fc_old","call_id":%q,"name":"run","arguments":"{}"},{"type":"function_call_output","call_id":%q,"output":"ok"},{"type":"future","call_id":%q,"nested":{"call_id":%q}},{"type":"future","call_id":7}]}`, digest, digest, short, long)
	retry := strings.Replace(initial, `"id":"fc_old",`, "", 1)
	response := fmt.Sprintf(`{"output":[{"type":"function_call","call_id":%q}]}`, long)

	for _, path := range []string{"/responses", "/v1/responses"} {
		t.Run(path, func(t *testing.T) {
			var sent []string
			service := syncService(t, func(w http.ResponseWriter, _ *http.Request, body string) {
				sent = append(sent, body)
				w.Header().Set("Content-Type", "application/json")
				if len(sent) == 1 {
					w.WriteHeader(400)
					_, _ = io.WriteString(w, stale400Body)
					return
				}
				_, _ = io.WriteString(w, response)
			})
			got := testRequest(service, "POST", path, history)
			if got.Code != 200 || got.Body.String() != response || len(sent) != 2 {
				t.Fatalf("期望重试一次并保留响应 ID，得到 %d %s，发送 %d 次", got.Code, got.Body, len(sent))
			}
			assertSameJSON(t, []byte(sent[0]), initial)
			assertSameJSON(t, []byte(sent[1]), retry)
		})
	}
}

func TestUpstreamSyncResponsesPassThrough(t *testing.T) {
	for _, tc := range []struct{ path, body string }{
		{"/responses", " { \"model\":\"gpt-4.1\", \"input\":[{\"type\":\"Other\",\"call_id\":null}]}\n"},
		{"/chat/completions", fmt.Sprintf(`{"model":"gpt-4.1","messages":[],"input":[{"type":"other","call_id":%q}]}`, strings.Repeat("a", 65))},
	} {
		t.Run(tc.path, func(t *testing.T) {
			var sent string
			service := syncService(t, func(w http.ResponseWriter, _ *http.Request, body string) {
				sent = body
				_, _ = io.WriteString(w, "{}")
			})
			got := testRequest(service, "POST", tc.path, tc.body)
			if got.Code != 200 || sent != tc.body {
				t.Fatalf("期望请求逐字节透传，得到 %d %q", got.Code, sent)
			}
		})
	}
}

func TestLongCallIDRetry(t *testing.T) {
	const refusal = `{"error":{"message":"Invalid 'input[312].call_id': string too long. Expected a string with maximum length 64, but got a string with length 88 instead."}}`
	long := strings.Repeat("a", 88)
	short := fmt.Sprintf("%x", sha256.Sum256([]byte(long)))
	for _, tc := range []struct{ path, messages string }{
		{"/v1/messages", `[{"role":"assistant","content":[{"type":"tool_use","id":"LONG"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"LONG"}]}]`},
		{"/chat/completions", `[{"role":"assistant","tool_calls":[{"id":"LONG"},{"id":"ok"}]},{"role":"tool","tool_call_id":"LONG"}]`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			body := `{"model":"gpt-4.1","metadata":{"id":"` + long + `"},"messages":` + tc.messages + `}`
			req, want := strings.ReplaceAll(body, "LONG", long), strings.ReplaceAll(body, "LONG", short)
			var sent []string
			s := samplingService(t, func(w http.ResponseWriter, body string) {
				sent = append(sent, body)
				if len(sent) == 1 {
					w.WriteHeader(422)
					io.WriteString(w, refusal)
				}
			})
			for range 2 {
				if w := testRequest(s, "POST", tc.path, req); w.Code != 200 {
					t.Fatalf("重试失败 %d %s", w.Code, w.Body)
				}
			}
			other := strings.Replace(req, "gpt-4.1", "claude-4", 1)
			testRequest(s, "POST", tc.path, other)
			if len(sent) != 4 || sent[0] != req || sent[1] != want || sent[2] != want || sent[3] != other {
				t.Errorf("调用和结果应配对，仅在成功后记住限制 %v", sent)
			}
			for _, msg := range []string{refusal, `{"error":{"message":"invalid request body; request payload: {\"id\":\"Invalid 'input[0].call_id': Expected a string with maximum length 64\"}"}}`} {
				sent = nil
				s := samplingService(t, func(w http.ResponseWriter, body string) {
					sent = append(sent, body)
					w.WriteHeader(400)
					io.WriteString(w, msg)
				})
				for range 2 {
					w := testRequest(s, "POST", tc.path, req)
					if w.Code != 400 || w.Body.String() != msg {
						t.Fatalf("错误未原样透传 %s", w.Body)
					}
				}
				if msg == refusal && (len(sent) != 4 || sent[2] != req) || msg != refusal && len(sent) != 2 {
					t.Fatalf("不应重试回显或记忆失败 %v", sent)
				}
			}
		})
	}
}

func TestCallIDsLearnedAfterImageRetry(t *testing.T) {
	long := strings.Repeat("x", 88)
	body := strings.Replace(imageCapChat(imageCapModel, 11, 1), `"content":"seen 0"`, `"tool_calls":[{"id":"`+long+`"}]`, 1)
	var sent []string
	s := syncService(t, func(w http.ResponseWriter, _ *http.Request, body string) {
		sent = append(sent, body)
		switch {
		case strings.Contains(body, long):
			w.WriteHeader(400)
			io.WriteString(w, `{"error":{"message":"Invalid 'input[1].call_id': Expected a string with maximum length 64"}}`)
		case strings.Count(body, imageCapURLPrefix) > 10:
			w.WriteHeader(400)
			io.WriteString(w, imageCap400)
		default:
			io.WriteString(w, imageCapOK)
		}
	})
	for range 2 {
		if w := testRequest(s, "POST", imageCapUpstream, body); w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	}
	if len(sent) != 4 || sent[2] != sent[3] {
		t.Fatalf("成功后应同时记住图片和调用 ID 的限制，实际发送 %d 次", len(sent))
	}
}

func TestGenerationUpstreamBrowserHeaders(t *testing.T) {
	for _, code := range []int{200, 400, 500} {
		s := syncService(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
			for _, key := range []string{"Set-Cookie", "Clear-Site-Data", "Service-Worker-Allowed", "Refresh", "Access-Control-Allow-Origin", "Access-Control-Expose-Headers", "Content-Security-Policy", "X-Content-Type-Options"} {
				w.Header().Set(key, "unsafe")
			}
			w.Header().Set("X-Request-Id", "keep")
			w.WriteHeader(code)
			io.WriteString(w, `{"message":"hello"}`)
		})
		w := testRequest(s, "POST", "/responses", `{"model":"gpt-4.1"}`)
		h := w.Header()
		if h.Get("Content-Security-Policy") != "sandbox" || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("X-Request-Id") != "keep" || strings.Contains(fmt.Sprint(h), "unsafe") || w.Code != code || w.Body.String() != `{"message":"hello"}` {
			t.Errorf("status=%d headers=%v body=%s", w.Code, h, w.Body)
		}
	}
}
