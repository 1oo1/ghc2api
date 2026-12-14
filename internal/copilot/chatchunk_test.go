package copilot

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
)

func TestChatStreamChunkObject(t *testing.T) {
	const missing = "data:  {\"choices\":[],  \"usage\":{\"object\":\"nested\",\"n\":1.00}}\r\n\r\n"
	const other = "data: {\"object\":null,\"choices\":[]}\n\ndata: {\"object\":\"custom\",\"choices\":[]}\n\n: ping\n\ndata: {\"error\":{}}\n\ndata: {\"choices\":[}\n\ndata: {\"choices\":null}\n\n"
	const tail = "data: [DONE]\n\ndata: {"
	wire := missing + other + missing + tail
	want := strings.ReplaceAll(wire, "{\"choices\":[],", "{\"object\":\"chat.completion.chunk\",\"choices\":[],")
	for _, tc := range []struct {
		path, contentType string
		status            int
		mend              bool
	}{
		{"/v1/chat/completions", "text/event-stream; charset=utf-8", 200, true},
		{"/chat/completions", "text/event-stream", 200, true},
		{"/v1/messages", "text/event-stream", 200, false},
		{"/responses", "text/event-stream", 200, false},
		{"/chat/completions", "application/json", 200, false},
		{"/chat/completions", "text/event-stream", 429, false},
	} {
		s := syncService(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
			w.Header().Set("Content-Type", tc.contentType)
			w.Header().Set("Content-Length", strconv.Itoa(len(wire)))
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, wire)
		})
		w := testRequest(s, "POST", tc.path, "{\"model\":\"gpt-4.1\",\"stream\":true}")
		expected := wire
		if tc.mend {
			expected = want
			if w.Result().Header.Get("Content-Length") != "" {
				t.Error("改写流不能沿用上游长度")
			}
		}
		if w.Code != tc.status || w.Body.String() != expected {
			t.Errorf("%s %d %s 返回 %d %q", tc.path, tc.status, tc.contentType, w.Code, w.Body.String())
		}
	}
	s := syncGeminiSSEService(t, io.NopCloser(iotest.OneByteReader(strings.NewReader(wire))), len(wire))
	w := testRequest(s, "POST", "/v1/chat/completions", "{\"model\":\"gpt-4.1\",\"stream\":true}")
	if w.Body.String() != want {
		t.Errorf("逐字节读取时得到 %q", w.Body.String())
	}
}

func TestChatStreamLongLineRecovery(t *testing.T) {
	var stream chatChunkStream
	large := `data: {"choices":[],"blob":"` + strings.Repeat("x", maxChatLine) + `"}`
	next := "data: {\"choices\":[]}\n"
	var out strings.Builder
	for i := 0; i < len(large); i += 1024 {
		out.Write(stream.write([]byte(large[i:min(i+1024, len(large))])))
	}
	if out.Len() != len(large) || len(stream.tail) != 0 {
		t.Fatal("超长行应立即释放")
	}
	out.Write(stream.write([]byte("\r\n" + next)))
	if out.String() != large+"\r\ndata: {\"object\":\"chat.completion.chunk\",\"choices\":[]}\n" {
		t.Fatal("应从下一行恢复改写")
	}
}

func TestChatStreamMultilineChunk(t *testing.T) {
	const event = "event: message\r\ndata:  {\"choices\":\r\n: ping\r\ndata: [],\"n\":1.00}\r\n\r\n"
	const tail = "data: {\"choices\":\ndata: ["
	wire := event + strings.Replace(event, `"n"`, `"object"`, 1) + tail
	want := strings.Replace(wire, `{"choices"`, `{"object":"chat.completion.chunk","choices"`, 1)
	for _, size := range []int{1, 17, len(wire)} {
		var stream chatChunkStream
		var out strings.Builder
		for i := 0; i < len(wire); i += size {
			out.Write(stream.write([]byte(wire[i:min(i+size, len(wire))])))
		}
		out.Write(stream.tail)
		if out.String() != want {
			t.Errorf("分片大小 %d，收到 %q", size, out.String())
		}
	}
}
