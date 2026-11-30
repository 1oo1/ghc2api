package copilot

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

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
