package copilot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

const syncGeminiTools = `[
  {"type":"function","function":{"name":"run","parameters":{"type":"object","properties":{
    "calls":{"type":"array","items":{"type":"object","properties":{"arguments":{"type":"object","description":"Payload","title":"Arguments","additionalProperties":true}}}},
    "[]":{"type":"object","properties":{},"additionalProperties":{}},
    "limited":{"type":"object","maxProperties":1},
    "map":{"type":"object","additionalProperties":{"type":"integer"}},
    "union":{"anyOf":[{"type":"object"},{"type":"null"}]}
  }}}},
  {"type":"function","function":{"name":"run","parameters":{"type":"object","properties":{"discarded":{"type":"object"}}}}},
  {"type":"function","function":{"name":"root","parameters":{"type":"object"}}}
]`

const syncGeminiWireArgs = `{"calls":[{"arguments":"{\"n\":9007199254740993}"},{"arguments":"[]"},{"arguments":"{bad"},{"arguments":{"native":1}}],"[]":"{\"tag\":true}","limited":"{}","map":"{}","union":"{}","discarded":"{}"}`
const syncGeminiClientArgs = `{"calls":[{"arguments":{"n":9007199254740993}},{"arguments":"[]"},{"arguments":"{bad"},{"arguments":{"native":1}}],"[]":{"tag":true},"limited":"{}","map":"{}","union":"{}","discarded":"{}"}`

func syncJSONAt(raw string, path ...any) string {
	value := json.RawMessage(raw)
	for _, step := range path {
		switch step := step.(type) {
		case string:
			var object map[string]json.RawMessage
			_ = json.Unmarshal(value, &object)
			value = object[step]
		case int:
			var array []json.RawMessage
			_ = json.Unmarshal(value, &array)
			if step >= len(array) {
				return ""
			}
			value = array[step]
		}
	}
	return string(value)
}

func syncJSONString(raw string) string {
	var value string
	_ = json.Unmarshal([]byte(raw), &value)
	return value
}

func syncGeminiChat(stream bool, history string) string {
	return fmt.Sprintf(`{"model":%q,"stream":%t,"messages":[%s{"role":"user","content":"go"}],"tools":%s}`, imageCapModel, stream, history, syncGeminiTools)
}

func syncGeminiCall(name, args string) string {
	return fmt.Sprintf(`{"id":"call_1","type":"function","function":{"name":%q,"arguments":%q}}`, name, args)
}

func TestUpstreamSyncGeminiFreeObjectJSON(t *testing.T) {
	for _, path := range []string{"/chat/completions", "/v1/chat/completions"} {
		t.Run(path, func(t *testing.T) {
			args := func(name, value string) string { return syncGeminiCall(name, value) }
			reply := `{"choices":[{"message":{"tool_calls":[` + args("run", syncGeminiWireArgs) + "," + args("unknown", syncGeminiWireArgs) + `]}}]}`
			var sent []string
			status := 200
			service := syncService(t, func(w http.ResponseWriter, _ *http.Request, body string) {
				sent = append(sent, body)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Length", strconv.Itoa(len(reply)))
				w.WriteHeader(status)
				_, _ = io.WriteString(w, reply)
			})
			w := testRequest(service, "POST", path, syncGeminiChat(false, ""))
			if w.Code != 200 || len(sent) != 1 {
				t.Fatalf("期望一次成功响应，得到 %d %s，发送 %d 次", w.Code, w.Body, len(sent))
			}
			params := syncJSONAt(sent[0], "tools", 0, "function", "parameters")
			nested := syncJSONAt(params, "properties", "calls", "items", "properties", "arguments")
			if syncJSONAt(nested, "type") != `"string"` || syncJSONAt(nested, "title") != `"Arguments"` ||
				!strings.Contains(syncJSONString(syncJSONAt(nested, "description")), "Payload") {
				t.Errorf("嵌套自由对象应变为带原描述和标题的字符串声明，得到 %s", nested)
			}
			if syncJSONAt(params, "properties", "[]", "type") != `"string"` ||
				syncJSONAt(params, "properties", "limited", "type") != `"object"` ||
				syncJSONAt(params, "properties", "map", "type") != `"object"` ||
				syncJSONAt(sent[0], "tools", 1, "function", "name") != `"root"` ||
				syncJSONAt(sent[0], "tools", 1, "function", "parameters", "type") != `"object"` {
				t.Errorf("字面属性 [] 应改写，受约束声明与根的类型应保留，Fit 应保留首个同名工具: %s", sent[0])
			}
			for i, want := range []string{syncGeminiClientArgs, syncGeminiWireArgs} {
				got := syncJSONString(syncJSONAt(w.Body.String(), "choices", 0, "message", "tool_calls", i, "function", "arguments"))
				if !json.Valid([]byte(got)) {
					t.Errorf("调用 %d 参数无效: %q", i, got)
					continue
				}
				assertSameJSON(t, []byte(got), want)
			}
			if length := w.Result().Header.Get("Content-Length"); length != "" && length != strconv.Itoa(w.Body.Len()) {
				t.Errorf("响应 Content-Length=%s，实际 %d", length, w.Body.Len())
			}
			history := `{"role":"assistant","tool_calls":[` + args("run", syncGeminiClientArgs) + ` ]},{"role":"tool","tool_call_id":"call_1","content":"ok"},`
			w = testRequest(service, "POST", path, syncGeminiChat(false, history))
			if w.Code != 200 || len(sent) != 2 {
				t.Fatalf("历史回放应成功，得到 %d %s，发送 %d 次", w.Code, w.Body, len(sent))
			}
			got := syncJSONString(syncJSONAt(sent[1], "messages", 0, "tool_calls", 0, "function", "arguments"))
			const replayArgs = `{"calls":[{"arguments":"{\"n\":9007199254740993}"},{"arguments":"[]"},{"arguments":"{bad"},{"arguments":"{\"native\":1}"}],"[]":"{\"tag\":true}","limited":"{}","map":"{}","union":"{}","discarded":"{}"}`
			assertSameJSON(t, []byte(got), replayArgs)
			status = 400
			w = testRequest(service, "POST", path, syncGeminiChat(false, ""))
			if w.Code != status || w.Body.String() != reply {
				t.Errorf("错误响应应逐字节透传，得到 %d %s", w.Code, w.Body)
			}
		})
	}
}

func syncGeminiSSEService(t *testing.T, body io.ReadCloser, length int) *Service {
	t.Helper()
	recorderClient := syncGenerationClient(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Length", strconv.Itoa(length))
		w.WriteHeader(200)
	})
	// 检索模型和交换 session 仍使用 recorder，只有生成响应的读取时序由测试控制。
	return testService(t, Config{APIKey: testAPIKey, Token: "sync-sse-oauth", Client: &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
		res, err := recorderClient.Transport.RoundTrip(r)
		if err == nil && r.URL.Path == "/chat/completions" {
			res.Body = body
			res.ContentLength = int64(length)
		}
		return res, err
	})}})
}

func syncSSEEvent(eol, data string) string {
	return "data: " + data + eol + eol
}

func TestUpstreamSyncGeminiFreeObjectSSE(t *testing.T) {
	for _, tc := range []struct{ name, eol string }{{"LF", "\n"}, {"CRLF", "\r\n"}} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := `{"choices":[{"index":9,"delta":{"content":"先发送"}}]}`
			start := `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"run","arguments":"{\"[]\":\""}} ]}},{"index":1,"delta":{"tool_calls":[{"index":0,"id":"b","function":{"name":"run","arguments":"{\"[]\":\"{\\\"b\\\":2}\"}"}},{"index":1,"id":"c","function":{"name":"unknown","arguments":"{\"[]\":\"{}\"}"}}]}}]}`
			middle := `{"choices":[{"index":0,"delta":{"content":"之间"}},{"index":1,"delta":{},"finish_reason":"tool_calls"}]}`
			end := `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{}\"}"}}]}}]}`
			finish := `{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`
			var wire strings.Builder
			for _, data := range []string{prefix, start, middle, end, finish, "[DONE]"} {
				wire.WriteString(syncSSEEvent(tc.eol, data))
			}
			service := syncGeminiSSEService(t, io.NopCloser(iotest.OneByteReader(strings.NewReader(wire.String()))), wire.Len())
			w := testRequest(service, "POST", "/v1/chat/completions", syncGeminiChat(true, ""))
			if w.Code != 200 || w.Result().Header.Get("Content-Length") != "" {
				t.Errorf("适配 SSE 应成功且写头前删除长度，得到 %d %v", w.Code, w.Result().Header)
			}
			normalized := strings.ReplaceAll(w.Body.String(), "\r\n", "\n")
			events := strings.Split(strings.TrimSuffix(normalized, "\n\n"), "\n\n")
			if len(events) != 6 || events[5] != "data: [DONE]" {
				t.Fatalf("期望保持六个事件及终止语义，得到 %q", w.Body.String())
			}
			wantStart := strings.Replace(start, `"{\"[]\":\""`, `""`, 1)
			wantStart = strings.Replace(wantStart, `"{\"[]\":\"{\\\"b\\\":2}\"}"`, `"{\"[]\":{\"b\":2}}"`, 1)
			wantEnd := strings.Replace(end, `"{}\"}"`, `"{\"[]\":{}}"`, 1)
			for i, want := range []string{prefix, wantStart, middle, wantEnd, finish} {
				got := strings.TrimSpace(strings.TrimPrefix(events[i], "data:"))
				for _, loc := range []struct{ event, choice int }{{1, 1}, {3, 0}} {
					if i != loc.event {
						continue
					}
					path := []any{"choices", loc.choice, "delta", "tool_calls", 0, "function", "arguments"}
					raw := syncJSONAt(got, path...)
					expected := syncJSONAt(want, path...)
					if !json.Valid([]byte(syncJSONString(raw))) {
						t.Fatalf("事件 %d 的完整参数不是 JSON: %s", i, raw)
					}
					assertSameJSON(t, []byte(syncJSONString(raw)), syncJSONString(expected))
					got = strings.Replace(got, raw, expected, 1)
				}
				assertSameJSON(t, []byte(got), `{"object":"chat.completion.chunk",`+want[1:])
			}
		})
	}
}

func TestGeminiStreamReleasesCompleteArgumentsInOrder(t *testing.T) {
	_, tools := geminiFreeRequest([]byte(syncGeminiChat(true, "")))
	stream := geminiFreeStream{tools: tools, calls: make(map[geminiCallKey]*geminiStreamCall), pending: make(map[int64]int)}
	event := func(index int, arg string) string {
		return syncSSEEvent("\n", fmt.Sprintf(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":%d,"function":{"name":"run","arguments":%q}}]}}]}`, index, arg))
	}
	const wire = `{"[]":"{\"x\":\"}\\\"{\"}"}`
	const want = `{"[]":{"x":"}\"{"}}`
	for i, r := range wire {
		out := stream.write([]byte(event(0, string(r))))
		if i < len(wire)-1 && len(out) != 0 {
			t.Fatalf("参数尚未完整便发出 %s", out)
		}
		if i == len(wire)-1 && !strings.HasSuffix(string(out), event(0, want)) {
			t.Fatalf("收到完整参数后未立即还原 %s", out)
		}
	}
	if got := string(stream.write([]byte(event(1, wire) + "data: [DONE]\n\n"))); got != event(1, want)+"data: [DONE]\n\n" {
		t.Fatalf("后续调用应独立还原，无需等待 finish_reason，得到 %q", got)
	}
}

func TestUpstreamSyncGeminiSSEFallback(t *testing.T) {
	prefix := syncSSEEvent("\n", `{"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"开头"}}]}`)
	pending := syncSSEEvent("\n", `{"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"run","arguments":"{\"[]\":\"{}\""}}]}}]}`)
	finish := syncSSEEvent("\n", `{"object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`) + syncSSEEvent("\n", "[DONE]")
	bigCall := syncSSEEvent("\n", fmt.Sprintf(`{"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":%q}}]}}]}`, strings.Repeat(" ", 256<<10)))
	for _, tc := range []struct{ name, tail string }{
		{"缺少终结", ""},
		{"断流保留尾部", "data: 未成帧尾部"},
		{"窗口连同未成帧尾部超限", "data: " + strings.Repeat("x", 1<<20)},
		{"单调用超限后收到终结", bigCall + finish},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := prefix + pending + tc.tail
			service := syncGeminiSSEService(t, io.NopCloser(strings.NewReader(wire)), len(wire))
			w := testRequest(service, "POST", "/chat/completions", syncGeminiChat(true, ""))
			if w.Code != 200 || w.Body.String() != wire {
				t.Errorf("降级应原样释放，得到 %d，响应 %d 字节，期望 %d 字节", w.Code, w.Body.Len(), len(wire))
			}
		})
	}
	t.Run("阻塞读取超时", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			reader, writer := io.Pipe()
			defer reader.Close()
			defer writer.Close()
			wire := prefix + pending
			tail := pending + finish
			service := syncGeminiSSEService(t, reader, len(wire)+len(tail))
			result := make(chan string, 1)
			// Wait 用于观察流的阶段，响应体的读写由 recorder 加锁。
			recorder, request := syncSSERequest(syncGeminiChat(true, ""))
			go func() {
				withTestAPIKey(service.Handler()).ServeHTTP(recorder, request)
				result <- recorder.bodyString()
			}()
			if _, err := io.WriteString(writer, prefix); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if got := recorder.bodyString(); got != prefix {
				t.Errorf("等待窗口之前的事件应及时转发，得到 %q", got)
			}
			if _, err := io.WriteString(writer, pending); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if got := recorder.bodyString(); got != prefix {
				t.Errorf("需要改写的事件应等待参数完整，得到 %q", got)
			}
			time.Sleep(3*time.Second + time.Millisecond)
			synctest.Wait()
			if got := recorder.bodyString(); got != wire {
				t.Errorf("即使上游仍阻塞，三秒后也应原样释放窗口，得到 %q", got)
			}
			if _, err := io.WriteString(writer, tail); err != nil {
				t.Fatal(err)
			}
			_ = writer.Close()
			if got := <-result; got != wire+tail {
				t.Errorf("超时后的调用及终结事件应逐字节透传，得到 %q", got)
			}
		})
	})
}

func TestUpstreamSyncGeminiSSEReview(t *testing.T) {
	call := func(index int, fields string) string {
		return syncSSEEvent("\n", fmt.Sprintf(`{"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":%d,"function":{"name":"run"%s}}]}}]}`, index, fields))
	}
	finish := func(reason string) string {
		return syncSSEEvent("\n", fmt.Sprintf(`{"object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":%q}]}`, reason)) + syncSSEEvent("\n", "[DONE]")
	}
	const args = `,"arguments":"{\"[]\":\"{}\""`
	assertPassthrough := func(t *testing.T, wire string) {
		t.Helper()
		service := syncGeminiSSEService(t, io.NopCloser(strings.NewReader(wire)), len(wire))
		w := testRequest(service, "POST", "/v1/chat/completions", syncGeminiChat(true, ""))
		if w.Code != http.StatusOK {
			t.Fatalf("期望成功响应，得到 %d", w.Code)
		}
		if got := w.Body.String(); got != wire {
			i := 0
			for i < min(len(got), len(wire)) && got[i] == wire[i] {
				i++
			}
			t.Errorf("响应应逐字节透传，首处差异在字节 %d，得到 %q，期望 %q", i, got[i:min(i+160, len(got))], wire[i:min(i+160, len(wire))])
		}
	}

	t.Run("未完成调用超过上限", func(t *testing.T) {
		var wire strings.Builder
		for i := 0; i < 1025; i++ {
			wire.WriteString(call(i, ""))
		}
		wire.WriteString(call(1025, args))
		wire.WriteString(finish("tool_calls"))
		assertPassthrough(t, wire.String())
	})
	for _, reason := range []string{"length", "content_filter"} {
		t.Run(reason, func(t *testing.T) {
			assertPassthrough(t, call(0, args)+finish(reason))
		})
	}
	t.Run("请求取消", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			reader, writer := io.Pipe()
			defer reader.Close()
			defer writer.Close()
			wire := call(0, args) + "data: 未成帧尾部"
			service := syncGeminiSSEService(t, reader, len(wire))
			recorder, request := syncSSERequest(syncGeminiChat(true, ""))
			ctx, cancel := context.WithCancel(request.Context())
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				withTestAPIKey(service.Handler()).ServeHTTP(recorder, request.WithContext(ctx))
			}()

			if _, err := io.WriteString(writer, wire); err != nil {
				t.Fatal(err)
			}
			// 保持写端打开，等上游读取阻塞后再取消请求。
			synctest.Wait()
			if got := recorder.bodyString(); got != "" {
				t.Errorf("取消前应保留待定窗口，得到 %q", got)
			}
			cancel()
			synctest.Wait()
			select {
			case <-done:
			default:
				t.Fatal("取消后 handler 应在上游写端仍打开时退出")
			}
			if _, err := io.WriteString(writer, ""); err != io.ErrClosedPipe {
				t.Errorf("handler 退出时应关闭上游读端，得到 %v", err)
			}
			if got := recorder.bodyString(); got != wire {
				t.Errorf("取消后应原样释放已接收的事件和未成帧尾部，得到 %q，期望 %q", got, wire)
			}
		})
	})
}

func TestGeminiStreamReusedToolIndexes(t *testing.T) {
	event := func(choice, index int, id, name, arg string) string {
		return syncSSEEvent("\n", fmt.Sprintf(`{"object":"chat.completion.chunk","choices":[{"index":%d,"delta":{"tool_calls":[{"index":%d,"id":%q,"function":{"name":%q,"arguments":%q}}]}}]}`, choice, index, id, name, arg))
	}
	const wire = `{"[]":"{}"}`
	const want = `{"[]":{}}`
	in := event(0, 0, "a", "run", wire) + event(0, 0, "b", "run", `{"[]":"`) + event(0, 0, "", "", "{}\"}") + event(0, 1, "c", "other", "{}") + event(1, 0, "d", "other", "{}")
	expected := event(0, 0, "a", "run", want) + event(0, 1, "b", "run", "") + event(0, 1, "", "", want) + event(0, 2, "c", "other", "{}") + event(1, 0, "d", "other", "{}")
	s := syncGeminiSSEService(t, io.NopCloser(iotest.OneByteReader(strings.NewReader(in))), len(in))
	w := testRequest(s, "POST", "/v1/chat/completions", syncGeminiChat(true, ""))
	if w.Body.String() != expected {
		t.Fatal(w.Body.String())
	}
}
