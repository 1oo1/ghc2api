package copilot

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
)

// 一张截断的历史图片就可能让后续每轮都收到 400。只替换协议中明确的图片块，
// 留下文字提示，避免整条消息变空。替换在计算视觉请求头与 Gemini 图片数量之前。
func omitBrokenImages(path string, body []byte) []byte {
	if !bytes.Contains(body, []byte("base64")) && !bytes.Contains(body, []byte(`\u`)) {
		return body
	}
	const notice = `[Image omitted: its data is incomplete or corrupted, so it could not be read.]`
	list, kind := "messages", "text"
	if path == "/responses" {
		list, kind = "input", "input_text"
	}
	replacement := `{"type":"` + kind + `","text":"` + notice + `"}`
	var edits []textEdit
	var visit func([]byte, int, bool)
	visit = func(content []byte, start int, allowTool bool) {
		eachObjectAt(content, func(part []byte, off int) bool {
			at := start + off
			var buf [16]byte
			typ := string(decodeASCIIString(lastJSONMember(part, "type").value, buf[:]))
			if allowTool && typ == "tool_result" {
				nested := lastJSONMember(part, "content")
				visit(nested.value, at+nested.valueAt, false)
			} else if imagePartBroken(path, typ, part) {
				edits = append(edits, textEdit{at, at + len(part), replacement})
			}
			return true
		})
	}
	items := lastJSONMember(body, list)
	eachObjectAt(items.value, func(item []byte, at int) bool {
		field := "content"
		if path == "/responses" {
			var buf [24]byte
			switch string(decodeASCIIString(lastJSONMember(item, "type").value, buf[:])) {
			case "function_call_output", "custom_tool_call_output":
				field = "output"
			}
		}
		content := lastJSONMember(item, field)
		visit(content.value, items.valueAt+at+content.valueAt, path == "/v1/messages")
		return true
	})
	out, _ := applyEdits(body, edits)
	return out
}

func imagePartBroken(path, kind string, part []byte) bool {
	var raw []byte
	var inline bool
	switch {
	case path == "/chat/completions" && kind == "image_url":
		raw = lastJSONMember(part, "image_url").value
		if firstByte(raw) == '{' {
			raw = lastJSONMember(raw, "url").value
		}
	case path == "/responses" && kind == "input_image":
		raw = lastJSONMember(part, "image_url").value
	case path == "/v1/messages" && kind == "image":
		source := lastJSONMember(part, "source").value
		var buf [6]byte
		switch string(decodeASCIIString(lastJSONMember(source, "type").value, buf[:])) {
		case "base64":
			raw = lastJSONMember(source, "data").value
			inline = true
		case "url":
			raw = lastJSONMember(source, "url").value
		}
	default:
		return false
	}
	if firstByte(raw) != '"' {
		return false
	}
	if bytes.IndexByte(raw, '\\') >= 0 {
		var decoded string
		if !decodeJSONString(raw, &decoded) {
			return false
		}
		raw = []byte(decoded)
	} else {
		raw = raw[1 : len(raw)-1]
	}
	if inline {
		return len(raw) > 0 && truncatedImage(raw)
	}
	header, payload, ok := bytes.Cut(raw, []byte(","))
	return ok && bytes.HasPrefix(header, []byte("data:")) && bytes.HasSuffix(header, []byte(";base64")) && truncatedImage(payload)
}

// encodedImage 只解码需要检查的文件头、块长度和结束标记，不分配整张图片或解压像素。
type encodedImage struct {
	data []byte
	size int
}

func (im encodedImage) read(at, n int) []byte {
	if at < 0 || n < 0 || n > im.size-at {
		return nil
	}
	src := im.data[at/3*4 : min((at+n+2)/3*4, len(im.data))]
	out := make([]byte, base64.RawStdEncoding.DecodedLen(len(src)))
	count, err := base64.RawStdEncoding.Decode(out, src)
	if err != nil || count < at%3+n {
		return nil
	}
	return out[at%3 : at%3+n]
}

func truncatedImage(raw []byte) bool {
	if len(raw) == 0 {
		return true
	}
	data := bytes.TrimRight(raw, "=")
	if len(data)%4 == 1 || len(raw)-len(data) > 2 || len(raw) != len(data) && len(raw)%4 != 0 {
		return false
	}
	for _, c := range data {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/') {
			return false
		}
	}
	im := encodedImage{data, base64.RawStdEncoding.DecodedLen(len(data))}
	h := im.read(0, min(16, im.size))
	switch {
	case len(h) == 16 && string(h) == "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR":
		// IHDR 必须完整，之后按声明的长度跳过各块，允许 IEND 之后有附加数据。
		if im.size < 33 {
			return false
		}
		at := 33
		for range 1 << 16 {
			chunk := im.read(at, 8)
			if len(chunk) < 8 || uint64(binary.BigEndian.Uint32(chunk))+12 > uint64(im.size-at) {
				return true
			}
			if string(chunk[4:]) == "IEND" {
				return false
			}
			at += 12 + int(binary.BigEndian.Uint32(chunk))
		}
	case bytes.HasPrefix(h, []byte{0xff, 0xd8, 0xff}):
		return im.truncatedJPEG(h)
	case len(h) >= 13 && (string(h[:6]) == "GIF87a" || string(h[:6]) == "GIF89a"):
		return im.truncatedGIF(h[10])
	case len(h) == 16 && string(h[:4]) == "RIFF" && string(h[8:12]) == "WEBP":
		return uint64(binary.LittleEndian.Uint32(h[4:8]))+8 > uint64(im.size)
	}
	return false
}

func (im encodedImage) truncatedJPEG(header []byte) bool {
	if len(header) < 6 || header[3] < 0xc0 || int(binary.BigEndian.Uint16(header[4:]))+4 > im.size {
		return false
	}
	end := []byte{0xff, 0xd9}
	// 动态照片的 EOI 后面可能还有视频。跳过 EXIF 等段，从扫描数据开始查找 EOI。
	at := 2
	for range 1 << 16 {
		b := im.read(at, 4)
		if len(b) < 4 || b[0] != 0xff {
			return true
		}
		switch marker := b[1]; {
		case marker == 0xff:
			at++
			continue
		case marker >= 0xd0 && marker <= 0xd7 || marker == 1:
			at += 2
			continue
		case marker == 0xd9:
			return true
		}
		n := int(binary.BigEndian.Uint16(b[2:]))
		if n < 2 || n > im.size-at-2 {
			return true
		}
		at += 2 + n
		if b[1] == 0xda {
			// 从扫描起点之后查找，避免把 EXIF 缩略图的 EOI 当作主图的结尾。
			tail := min(im.size-at, 4096)
			if bytes.Contains(im.read(im.size-tail, tail), end) {
				return false
			}
			for ; at+1 < im.size; at += 4095 {
				if bytes.Contains(im.read(at, min(4096, im.size-at)), end) {
					return false
				}
			}
			return true
		}
	}
	return false
}

// GIF 只遍历色表、图像与扩展块，不调用会按图像尺寸分配内存的像素解码器。
func (im encodedImage) truncatedGIF(packed byte) bool {
	if b := im.read(im.size-1, 1); len(b) == 1 && b[0] == 0x3b {
		return false
	}
	table := func(p byte) int {
		if p&0x80 == 0 {
			return 0
		}
		return 3 << (1 + (p & 7))
	}
	at := 13 + table(packed)
	for steps := 0; steps < 1<<18; steps++ {
		b := im.read(at, 1)
		if len(b) == 0 {
			return true
		}
		switch b[0] {
		case 0x3b:
			return false
		case 0x21:
			at += 2 // 扩展引导符与标签
		case 0x2c:
			desc := im.read(at, 10)
			if len(desc) == 0 {
				return true
			}
			at += 11 + table(desc[9]) // 图像描述符、局部色表、LZW 初始码长
		default:
			return false
		}
		for ; steps < 1<<18; steps++ {
			n := im.read(at, 1)
			if len(n) == 0 {
				return true
			}
			at += 1 + int(n[0])
			if n[0] == 0 {
				break
			}
		}
	}
	return false
}
