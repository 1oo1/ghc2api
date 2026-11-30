package copilot

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestUpstreamSyncGeminiImageGroups(t *testing.T) {
	a, b, c := imageCapPart(0), imageCapPart(1), imageCapPart(2)
	detail := strings.Replace(c, `"url":`, `"detail":"high","url":`, 1)
	history := []string{a, b, b, a, c, detail}
	latest := []string{c, c}
	for i := range 6 {
		latest = append(latest, imageCapPart(90+i))
	}
	var sent []string
	service := syncService(t, func(w http.ResponseWriter, _ *http.Request, body string) {
		sent = append(sent, body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Count(body, imageCapURLPrefix) > 10 {
			w.WriteHeader(400)
			_, _ = io.WriteString(w, imageCap400)
			return
		}
		_, _ = io.WriteString(w, imageCapOK)
	})
	over := syncImageChat(history, latest)
	got := testRequest(service, "POST", "/v1/chat/completions", over)
	if got.Code != 200 || len(sent) != 2 || sent[0] != over {
		t.Fatalf("期望原样首发、学习上限后成功重试一次，得到 %d %s，发送 %d 次", got.Code, got.Body, len(sent))
	}

	var request struct {
		Messages []struct{ Content json.RawMessage }
	}
	if err := json.Unmarshal([]byte(sent[1]), &request); err != nil || len(request.Messages) != 3 {
		t.Fatalf("学习上限后请求结构错误: %v %s", err, sent[1])
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(request.Messages[0].Content, &parts); err != nil || len(parts) != len(history) {
		t.Fatalf("应保留历史部件位置: %v %s", err, request.Messages[0].Content)
	}
	// B 的最后代表早于 A；C 已在最新消息中，带不同 detail 的同 URL 图仍应保留。
	prompts := map[int]string{}
	expected := append([]string(nil), history...)
	for _, i := range []int{0, 1, 2, 4} {
		var part struct{ Type, Text string }
		if err := json.Unmarshal(parts[i], &part); err != nil || part.Type != "text" || strings.TrimSpace(part.Text) == "" {
			t.Errorf("历史位置 %d 应替换为文本提示，得到 %s", i, parts[i])
		}
		prompts[i] = part.Text
		expected[i] = string(parts[i])
	}
	if prompts[1] != prompts[2] || prompts[0] != prompts[4] || prompts[0] == prompts[1] {
		t.Errorf("淘汰整组与移除重复应使用可区分的提示: %v", prompts)
	}
	if sent[1] != syncImageChat(expected, latest) {
		t.Errorf("应仅修改被裁剪图的位置，其余字节保留: %s", sent[1])
	}

	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"已学习的上限", over, 200},
		{"恰好十张", syncImageChat([]string{c, c}, latest), 200},
		{"最新消息自身超限", syncImageChat(nil, append(append([]string(nil), latest...), a, b, c)), 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(sent)
			w := testRequest(service, "POST", "/v1/chat/completions", tc.body)
			want := tc.body
			if tc.body == over {
				want = sent[1]
			}
			if w.Code != tc.status || len(sent) != before+1 || sent[before] != want {
				t.Errorf("期望一次上游请求且请求体符合保护规则，得到 %d %s，发送 %d 次", w.Code, w.Body, len(sent)-before)
			}
		})
	}
}

func syncImageChat(old, recent []string) string {
	return fmt.Sprintf("{\n\"model\":%q,\"messages\":[{\"role\":\"user\",\"content\":[%s]},{\"role\":\"assistant\",\"content\":\"seen\"},{\"role\":\"user\",\"content\":[%s]}],\n\"temperature\" : 1.0\n}", imageCapModel, strings.Join(old, ","), strings.Join(recent, ","))
}

func TestUpstreamSyncGeminiImageTighterCap(t *testing.T) {
	a, b := imageCapPart(0), imageCapPart(1)
	var latest []string
	for i := range 8 {
		latest = append(latest, imageCapPart(90+i))
	}
	request := syncImageChat([]string{a, a, b}, latest)
	first := syncImageChat([]string{duplicateHistoryImage, a, b}, latest)
	for _, tc := range []struct {
		name, denial     string
		status, attempts int
	}{
		{"上限降至九张", strings.Replace(imageCap400, "is 10, got 12", "is 9, got 10", 1), http.StatusOK, 2},
		{"上限仍为十张", strings.Replace(imageCap400, "got 12", "got 10", 1), http.StatusBadRequest, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent []string
			service := syncService(t, func(w http.ResponseWriter, _ *http.Request, body string) {
				sent = append(sent, body)
				w.Header().Set("Content-Type", "application/json")
				if len(sent) == 1 {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, tc.denial)
					return
				}
				_, _ = io.WriteString(w, imageCapOK)
			})
			service.learnImageCap(imageCapModel, 10)
			got := testRequest(service, http.MethodPost, "/v1/chat/completions", request)
			if got.Code != tc.status || len(sent) != tc.attempts {
				t.Fatalf("期望状态 %d、上游发送 %d 次，得到 %d %s，发送 %d 次",
					tc.status, tc.attempts, got.Code, got.Body, len(sent))
			}
			if sent[0] != first {
				t.Fatalf("首发应仅替换较早的 A 为重复提示，得到 %s", sent[0])
			}
			if tc.attempts == 1 {
				if got.Body.String() != tc.denial {
					t.Errorf("相同上限拒绝应原样返回，得到 %s", got.Body)
				}
				return
			}
			want := syncImageChat([]string{omittedHistoryImage, omittedHistoryImage, b}, latest)
			if sent[1] != want {
				t.Errorf("重试应将两处 A 都替换为同一超限提示并保留其他字节\n得到 %s\n期望 %s", sent[1], want)
			}
		})
	}
}
