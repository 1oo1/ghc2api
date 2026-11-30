package copilot

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func syncClient(serve http.HandlerFunc) *http.Client {
	return &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		serve(w, r)
		return w.Result(), nil
	})}
}

func syncService(t *testing.T, reply func(http.ResponseWriter, *http.Request, string)) *Service {
	t.Helper()
	return testService(t, Config{APIKey: testAPIKey, Token: "sync-oauth", Client: syncGenerationClient(t, reply)})
}

func syncGenerationClient(t *testing.T, reply func(http.ResponseWriter, *http.Request, string)) *http.Client {
	t.Helper()
	return syncClient(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/copilot_internal/v2/token":
			testSession(w, "", time.Now().Add(time.Hour))
		case "/models":
			models := strings.TrimSuffix(testModels, "]}")
			_, _ = io.WriteString(w, models+","+modelEntry(imageCapModel, "Gemini Carbon")+"]}")
		case "/responses", "/chat/completions", "/v1/messages":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("读取上游请求体失败: %v", err)
				w.WriteHeader(500)
				return
			}
			reply(w, r, string(body))
		default:
			t.Errorf("意外的上游端点: %s", r.URL.Path)
			w.WriteHeader(500)
		}
	})
}

type syncSSERecorder struct {
	*httptest.ResponseRecorder
	mu sync.Mutex
}

func (r *syncSSERecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ResponseRecorder.Write(p)
}

func (r *syncSSERecorder) bodyString() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Body.String()
}

func syncSSERequest(body string) (*syncSSERecorder, *http.Request) {
	request := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	return &syncSSERecorder{ResponseRecorder: httptest.NewRecorder()}, request
}
