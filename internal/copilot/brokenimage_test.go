package copilot

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"strings"
	"testing"
)

func encodedPicture(t *testing.T, format string) []byte {
	t.Helper()
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 32, 32))
	var err error
	switch format {
	case "png":
		err = png.Encode(&buf, img)
	case "jpeg":
		err = jpeg.Encode(&buf, img, nil)
	case "gif":
		err = gif.Encode(&buf, img, nil)
	case "webp":
		return []byte("RIFF\x10\x00\x00\x00WEBPVP8L\x04\x00\x00\x00abcd")
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestBrokenImageFormats(t *testing.T) {
	// APP1 缩略图的结束标记不能代替扫描数据之后主图的 EOI。
	exif := []byte{0xff, 0xd8, 0xff, 0xe1, 0, 6, 0xff, 0xd8, 0xff, 0xd9, 0xff, 0xda, 0, 2, 1, 2}
	if !truncatedImage([]byte(base64.StdEncoding.EncodeToString(exif))) {
		t.Error("漏判缩略图完整、主图截断的 JPEG")
	}
	for _, fmt := range []string{"png", "jpeg", "gif", "webp"} {
		t.Run(fmt, func(t *testing.T) {
			data := encodedPicture(t, fmt)
			for _, tc := range []struct {
				data   []byte
				broken bool
			}{
				{data, false}, {data[:len(data)-1], true}, {data[:12], false},
				{append(bytes.Clone(data), bytes.Repeat([]byte{0}, 8192)...), false},
			} {
				for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding} {
					if truncatedImage([]byte(encoding.EncodeToString(tc.data))) != tc.broken {
						t.Errorf("长度 %d/%d，预期截断=%v", len(tc.data), len(data), tc.broken)
					}
				}
			}
		})
	}
	pngData := encodedPicture(t, "png")
	b64 := base64.StdEncoding.EncodeToString
	for _, ish := range []string{b64(pngData[:20]), b64([]byte("other picture")), b64(pngData[:33]) + "\n", b64(pngData[:33]) + "?", b64(pngData[:33]) + "===="} {
		if truncatedImage([]byte(ish)) {
			t.Errorf("不应判成截断 %q", ish)
		}
	}
	for _, n := range []int{33, 40, len(pngData) - 12} {
		if !truncatedImage([]byte(b64(pngData[:n]))) {
			t.Errorf("没有识别截断的 PNG，长度 %d", n)
		}
	}
}

func TestBrokenImagesOnWire(t *testing.T) {
	data := encodedPicture(t, "png")
	good := base64.StdEncoding.EncodeToString(data)
	cut := base64.StdEncoding.EncodeToString(data[:len(data)-12])
	for _, tc := range []struct{ path, content string }{
		{"/chat/completions", `"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,CUT"}}]},{"role":"assistant","content":"ok"}]`},
		{"/chat/completions", `"messages":[{"role":"user","content":[{"type":"image_url","image_url":"data:image/png;base64,CUT"}]}]`},
		{"/responses", `"input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,CUT"}]}]`},
		{"/responses", `"input":[{"role":"user","content":[{"type":"input_image","image_url":{"url":"data:image/png;base64,CUT","detail":"high"}}]}]`},
		{"/responses", `"input":[{"type":"function_call_output","call_id":"t","output":[{"type":"input_image","image_url":{"url":"data:image/png;base64,CUT"}}]}]`},
		{"/responses", `"input":[{"type":"function_call_output","call_id":"t","output":[{"type":"input_image","image_url":"data:image/png;base64,CUT"}]}]`},
		{"/responses", `"input":[{"type":"custom_tool_call_output","call_id":"t","output":[{"type":"input_image","image_url":"data:image/png;base64,CUT"}]}]`},
		{"/v1/messages", `"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","data":"CUT"}}]}]`},
		{"/v1/messages", `"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"image","source":{"type":"url","url":"data:image/png;base64,CUT"}}]}]}]`},
	} {
		body := `{"model":"gpt-4.1", "metadata":{"n":1.00,"url":"data:image/png;base64,MARK"},` + tc.content + "}"
		var got, vision string
		s := syncService(t, func(w http.ResponseWriter, r *http.Request, upstream string) {
			got = upstream
			vision = r.Header.Get("Copilot-Vision-Request")
		})
		w := testRequest(s, "POST", tc.path, strings.Replace(body, "CUT", cut, 1))
		kind := "text"
		if tc.path == "/responses" {
			kind = "input_text"
		}
		if w.Code != 200 || vision != "" || !strings.Contains(got, `{"type":"`+kind+`","text":"[Image omitted:`) || strings.Contains(got, cut) || !strings.Contains(got, `"n":1.00,"url":"data:image/png;base64,MARK"`) {
			t.Errorf("%s 截断图片，状态 %d，视觉标记 %q，收到 %s", tc.path, w.Code, vision, got)
		}
		whole := strings.Replace(body, "CUT", good, 1)
		w = testRequest(s, "POST", tc.path, whole)
		if w.Code != 200 || got != whole || vision != "true" {
			t.Errorf("完整图片有改动 %s", got)
		}
	}
}

func TestBrokenImageMixedChat(t *testing.T) {
	body := `{"model":"gemini-4-carbon","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,"}},{"type":"image_url","image_url":{"url":"https://example.org/a"}},{"type":"text","text":"data:image/png;base64,"}]}],"example":{"type":"image_url","image_url":{"url":"data:image/png;base64,"}}}`
	s := syncService(t, func(w http.ResponseWriter, r *http.Request, got string) {
		if r.Header.Get("Copilot-Vision-Request") != "true" || strings.Count(got, "Image omitted") != 1 || strings.Count(got, "data:image/png;base64,") != 2 || !strings.Contains(got, "https://example.org/a") {
			t.Errorf("混合图片 %s", got)
		}
	})
	if w := testRequest(s, "POST", "/chat/completions", body); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
}
